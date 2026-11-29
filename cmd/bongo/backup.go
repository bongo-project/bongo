package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/bongo-project/bongo/internal/backup"
)

var (
	backupTo      string
	backupFrom    string
	backupUser    string
	backupSubject string
	backupSender  string
	backupSince   string
	backupUntil   string
	backupLimit   int
	backupJSON    bool
)

var backupCmd = &cobra.Command{
	Use:   "backup",
	Short: "Back up one account, or search a backup",
}

var backupUserCmd = &cobra.Command{
	Use:   "user ADDRESS",
	Short: "Back up one account into a directory on the server",
	Long: "Writes the account's keys, grants, group memberships and every blob its\n" +
		"messages reference into --to, a directory on the server's filesystem (not\n" +
		"inside storage.data_dir). The account stays online: the keys are read from a\n" +
		"consistent snapshot. Run it on the leader for the latest state; a follower\n" +
		"backs up what it has applied. A blob already in the directory is not copied\n" +
		"again. The files hold the account's password hash and authenticator secret:\n" +
		"protect the directory like the data directory. Runs against the node's\n" +
		"control listener.",
	Args:          cobra.ExactArgs(1),
	RunE:          runBackupUser,
	SilenceUsage:  true,
	SilenceErrors: true,
}

var backupSearchCmd = &cobra.Command{
	Use:   "search",
	Short: "List messages in a backup by subject, sender and date",
	Long: "Lists messages in the newest complete backup of --user found in --from. The\n" +
		"account is found from the backup's manifest, so it can be one that was deleted.\n" +
		"--since and --until take RFC 3339 or YYYY-MM-DD (--until includes that day).\n" +
		"At most --limit rows (default 100, at most 1000) are printed, newest first;\n" +
		"when the list is cut, a notice goes to stderr and the exit status is still 0.",
	Args:          cobra.NoArgs,
	RunE:          runBackupSearch,
	SilenceUsage:  true,
	SilenceErrors: true,
}

func init() {
	addControlFlags := func(c *cobra.Command) {
		c.Flags().StringVar(&userHTTPAddr, "http-addr", "http://127.0.0.1:8081", "URL of the running node's control listener (server.control_addr)")
		c.Flags().StringVar(&userSessionSecret, "session-secret", "", "web.session_secret of the node, required to authenticate the internal request (falls back to BONGO_WEB_SESSION_SECRET)")
	}
	addControlFlags(backupUserCmd)
	backupUserCmd.Flags().StringVar(&backupTo, "to", "", "Backup directory on the server (absolute path, required)")
	backupUserCmd.Flags().BoolVar(&backupJSON, "json", false, "Print the manifest as JSON")
	if err := backupUserCmd.MarkFlagRequired("to"); err != nil {
		panic(err)
	}

	addControlFlags(backupSearchCmd)
	backupSearchCmd.Flags().StringVar(&backupFrom, "from", "", "Backup directory on the server (required)")
	backupSearchCmd.Flags().StringVar(&backupUser, "user", "", "Primary address or user id of the account (required)")
	backupSearchCmd.Flags().StringVar(&backupSubject, "subject", "", "Subject contains (case-insensitive)")
	backupSearchCmd.Flags().StringVar(&backupSender, "sender", "", "Sender contains (case-insensitive)")
	backupSearchCmd.Flags().StringVar(&backupSince, "since", "", "Received on or after (RFC 3339 or YYYY-MM-DD)")
	backupSearchCmd.Flags().StringVar(&backupUntil, "until", "", "Received on or before (RFC 3339 or YYYY-MM-DD, whole day)")
	backupSearchCmd.Flags().IntVar(&backupLimit, "limit", backup.DefaultSearchLimit, "Most rows to print (at most 1000)")
	backupSearchCmd.Flags().BoolVar(&backupJSON, "json", false, "Print the result as JSON")
	for _, f := range []string{"from", "user"} {
		if err := backupSearchCmd.MarkFlagRequired(f); err != nil {
			panic(err)
		}
	}

	backupCmd.AddCommand(backupUserCmd, backupSearchCmd)
	rootCmd.AddCommand(backupCmd)
}

// absDir makes the operator's path absolute, as the server requires.
func absDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", p, err)
	}
	return abs, nil
}

func backupFailure(status int, body []byte) error {
	return fmt.Errorf("server returned %d: %s", status, bytes.TrimSpace(body))
}

func runBackupUser(cmd *cobra.Command, args []string) error {
	dir, err := absDir(backupTo)
	if err != nil {
		return err
	}
	status, body, err := postControl("/internal/backup/user", map[string]any{"address": args[0], "dir": dir})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return backupFailure(status, body)
	}
	out := cmd.OutOrStdout()
	if backupJSON {
		_, _ = out.Write(body)
		return nil
	}
	var m backup.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return fmt.Errorf("parsing response: %w", err)
	}
	fmt.Fprintf(out, "backed up %s (id %s): %d keys, %d blobs (%d copied, %d already present)\n",
		m.Address, m.UserID, m.KeyCount, m.BlobCount, m.BlobsCopied, m.BlobCount-m.BlobsCopied-m.BlobsMissing-m.BlobsCorrupt)
	fmt.Fprintf(out, "key file %s, applied index %d\n", m.KeyFile, m.AppliedIndex)
	if m.BlobsMissing > 0 || m.BlobsCorrupt > 0 {
		return fmt.Errorf("backup is incomplete: %d blobs no longer on the server, %d refused for failing their hash check (see the server log)", m.BlobsMissing, m.BlobsCorrupt)
	}
	return nil
}

func runBackupSearch(cmd *cobra.Command, _ []string) error {
	dir, err := absDir(backupFrom)
	if err != nil {
		return err
	}
	status, body, err := postControl("/internal/backup/search", map[string]any{
		"dir": dir, "user": backupUser, "subject": backupSubject, "sender": backupSender,
		"since": backupSince, "until": backupUntil, "limit": backupLimit,
	})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return backupFailure(status, body)
	}
	out := cmd.OutOrStdout()
	if backupJSON {
		_, _ = out.Write(body)
		return nil
	}
	var res backup.SearchResult
	if err := json.Unmarshal(body, &res); err != nil {
		return fmt.Errorf("parsing response: %w", err)
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "DATE\tFROM\tSUBJECT\tMAILBOX\tGUID")
	for _, h := range res.Items {
		fmt.Fprintln(tw, strings.Join([]string{h.Date, clean(h.From), clean(h.Subject), clean(h.Mailbox), clean(h.GUID)}, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("writing output: %w", err)
	}
	// A cut list is a successful search: the notice goes to stderr so a
	// script reading stdout gets only rows, and the exit status stays 0.
	if res.Truncated {
		fmt.Fprintf(cmd.ErrOrStderr(), "showing %d of %d matches; narrow the search or raise --limit\n", len(res.Items), res.Matched)
	}
	return nil
}

// clean drops control characters (message text can hold escape sequences) and
// tabs, which would break the columns.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
