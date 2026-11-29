package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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

	restoreFrom        string
	restoreAt          string
	restoreMailbox     string
	restoreMessages    string
	restoreMode        string
	restoreSourceUser  string
	restoreIgnoreQuota bool
	restoreList        bool
	restoreJSON        bool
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

	addControlFlags(restoreUserCmd)
	f := restoreUserCmd.Flags()
	f.StringVar(&restoreFrom, "from", "", "Backup directory on the server (absolute path, required)")
	f.StringVar(&restoreAt, "at", "", "Backup run to use: its stamp (as --list prints it) or an RFC 3339 time; the newest complete run at or before it. Default: the latest")
	f.StringVar(&restoreMailbox, "mailbox", "", "Restore only this folder of the backup")
	f.StringVar(&restoreMessages, "messages", "", "Restore only these messages: comma-separated ids as `bongo backup search` prints them (at most 1000)")
	f.StringVar(&restoreMode, "mode", backup.ModeRestored, "restored: copy into new folders \"Restored DATE/NAME\"; replace: roll the folders back to the backup (the account is saved as a backup run first)")
	f.StringVar(&restoreSourceUser, "source-user", "", "User id of the account's directory in the backup, when several claim the address")
	f.BoolVar(&restoreIgnoreQuota, "ignore-quota", false, "Restore even when it would pass the account's quota (logged)")
	f.BoolVar(&restoreList, "list", false, "List the backup runs of the account and write nothing")
	f.BoolVar(&restoreJSON, "json", false, "Print the result as JSON")
	if err := restoreUserCmd.MarkFlagRequired("from"); err != nil {
		panic(err)
	}
	restoreCmd.AddCommand(restoreUserCmd)
	rootCmd.AddCommand(restoreCmd)
}

var restoreCmd = &cobra.Command{
	Use:   "restore",
	Short: "Restore an account from a backup",
}

var restoreUserCmd = &cobra.Command{
	Use:   "user ADDRESS",
	Short: "Restore messages of one account from a backup directory on the server",
	Long: "Restores mail from a backup made by `bongo backup user`. The account must\n" +
		"exist already: create it with `bongo user create` first. Nothing about the\n" +
		"account itself is restored: not its password, authenticator secret, app\n" +
		"passwords, settings, contacts or calendars; only mail and tag definitions.\n" +
		"If the account was deleted and created again, the backup is found by address\n" +
		"and restored into the new account.\n\n" +
		"Mode restored (default) copies each folder into \"Restored DATE/NAME\" and\n" +
		"touches nothing else. Mode replace rolls the folders back to the backup: the\n" +
		"account is first saved as a new run in the same directory, the backed-up\n" +
		"messages that are missing are put back, and only then are the messages that\n" +
		"are not in the backup removed. --mailbox and --messages narrow either mode;\n" +
		"replace with --messages removes nothing.\n\n" +
		"A restore that stops part way reports how far it got; run it again with the\n" +
		"same --at (the run stamp it printed) to finish without duplicates. Run it on\n" +
		"the leader. The exit status is non-zero when the restore is incomplete or\n" +
		"any message was skipped (no body in the backup, or a blob that failed its\n" +
		"hash check). Runs against the node's control listener.",
	Args:          cobra.ExactArgs(1),
	RunE:          runRestoreUser,
	SilenceUsage:  true,
	SilenceErrors: true,
}

func runRestoreUser(cmd *cobra.Command, args []string) error {
	dir, err := absDir(restoreFrom)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if restoreList {
		status, body, err := postControl("/internal/backup/runs", map[string]any{
			"dir": dir, "address": args[0], "source_user": restoreSourceUser,
		})
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return backupFailure(status, body)
		}
		if restoreJSON {
			_, _ = out.Write(body)
			return nil
		}
		var res struct {
			Runs []backup.RunInfo `json:"runs"`
		}
		if err := json.Unmarshal(body, &res); err != nil {
			return fmt.Errorf("parsing response: %w", err)
		}
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "RUN\tADDRESS\tUSER\tKEYS\tBLOBS\tMISSING\tCORRUPT\tPARTIAL")
		for _, r := range res.Runs {
			partial := "no"
			if r.Partial {
				partial = "yes"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\n", clean(r.Run), clean(r.Address), clean(r.UserID), r.KeyCount, r.BlobCount, r.BlobsMissing, r.BlobsCorrupt, partial)
		}
		return tw.Flush()
	}

	msgs, err := backup.ParseMessages(restoreMessages)
	if err != nil {
		return err
	}
	status, body, err := postControl("/internal/backup/restore", backup.RestoreRequest{
		Dir: dir, Address: args[0], SourceUser: restoreSourceUser, At: restoreAt, Mailbox: restoreMailbox,
		Messages: msgs, Mode: restoreMode, IgnoreQuota: restoreIgnoreQuota,
	})
	if err != nil {
		return err
	}
	var res backup.RestoreResult
	parsed := json.Unmarshal(body, &res) == nil && res.Run != ""
	if status != http.StatusOK && !parsed {
		return backupFailure(status, body)
	}
	if restoreJSON {
		_, _ = out.Write(body)
	} else {
		printRestore(out, &res)
	}
	switch {
	case !res.Complete:
		return fmt.Errorf("restore is incomplete (%s); run it again with --at %s to finish it", clean(res.ErrorClass), clean(res.Run))
	case res.Skipped() > 0:
		return fmt.Errorf("%d messages were skipped: no body in the backup, a blob that failed its hash check, or a folder name that is not allowed", res.Skipped())
	}
	return nil
}

func printRestore(out io.Writer, res *backup.RestoreResult) {
	fmt.Fprintf(out, "run %s, mode %s\n", clean(res.Run), clean(res.Mode))
	if res.SafetyBackup != "" {
		fmt.Fprintf(out, "account saved first as run %s\n", clean(res.SafetyBackup))
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FROM\tTO\tRESTORED\tPRESENT\tNO BODY\tCORRUPT\tBAD NAME\tREMOVED")
	for _, m := range res.Mailboxes {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n", clean(m.Source), clean(m.Target), m.Restored, m.AlreadyPresent,
			m.SkippedNoBody, m.SkippedCorrupt, m.SkippedInvalidName, m.Expunged)
	}
	_ = tw.Flush()
	if res.TagsCreated > 0 {
		fmt.Fprintf(out, "%d tag definitions created\n", res.TagsCreated)
	}
	for _, g := range res.NotFound {
		fmt.Fprintf(out, "not in the run: %s\n", clean(g))
	}
	if res.Complete {
		fmt.Fprintln(out, "complete")
	}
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
