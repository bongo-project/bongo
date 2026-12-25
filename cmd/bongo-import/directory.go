package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/net/html"

	"github.com/bongo-project/bongo/internal/importer"
)

var (
	dirWebURL      string
	dirWebCAFile   string
	dirMailOnly    bool
	dirContactOnly bool
	dirCalOnly     bool
	dirYes         bool
)

// discovery holds classified files found during directory scan.
type discovery struct {
	mboxFiles   []string            // .mbox / .mbx files
	emlByFolder map[string][]string // parent dir name -> []eml paths
	maildirs    []string            // Maildir root paths
	vcfFiles    []string            // .vcf files
	icsFiles    []string            // .ics files
}

var directoryCmd = &cobra.Command{
	Use:   "directory <path>",
	Short: "Recursively scan a directory and import mail, contacts, and calendar files",
	Long: `Walks a directory tree and classifies files by extension:

  .mbox / .mbx  -> mail (IMAP APPEND via mbox parser)
  .eml          -> mail (IMAP APPEND, grouped by parent directory)
  Maildir/      -> mail (IMAP APPEND, auto-detected by cur/ or new/ subdirs)
  .vcf          -> contacts (HTTP POST to web API)
  .ics          -> calendar (HTTP POST to web API)

Mail is imported via the standard IMAP APPEND pipeline (--dst-* flags).
Contacts and calendar files are uploaded to the bongo-go web API (--web-url flag).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := readDstPass(); err != nil {
			return err
		}

		logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
		rootDir := args[0]

		// Discover files.
		disc, err := scanDirectory(rootDir)
		if err != nil {
			return fmt.Errorf("scanning directory: %w", err)
		}

		// Apply type filters.
		if dirMailOnly {
			disc.vcfFiles = nil
			disc.icsFiles = nil
		}
		if dirContactOnly {
			disc.mboxFiles = nil
			disc.emlByFolder = nil
			disc.maildirs = nil
			disc.icsFiles = nil
		}
		if dirCalOnly {
			disc.mboxFiles = nil
			disc.emlByFolder = nil
			disc.maildirs = nil
			disc.vcfFiles = nil
		}

		// Count EML files across all folders.
		emlCount := 0
		for _, files := range disc.emlByFolder {
			emlCount += len(files)
		}

		if len(disc.mboxFiles) == 0 && emlCount == 0 && len(disc.maildirs) == 0 &&
			len(disc.vcfFiles) == 0 && len(disc.icsFiles) == 0 {
			logger.Info("no importable files found", "path", rootDir)
			return nil
		}

		// Print summary and confirm.
		fmt.Fprintf(os.Stderr, "\nFound in %s:\n", rootDir)
		if len(disc.mboxFiles) > 0 || emlCount > 0 || len(disc.maildirs) > 0 {
			parts := []string{}
			if len(disc.mboxFiles) > 0 {
				parts = append(parts, fmt.Sprintf("%d .mbox files", len(disc.mboxFiles)))
			}
			if emlCount > 0 {
				parts = append(parts, fmt.Sprintf("%d .eml files", emlCount))
			}
			if len(disc.maildirs) > 0 {
				parts = append(parts, fmt.Sprintf("%d Maildir directories", len(disc.maildirs)))
			}
			fmt.Fprintf(os.Stderr, "  Mail:     %s\n", strings.Join(parts, ", "))
		}
		if len(disc.vcfFiles) > 0 {
			fmt.Fprintf(os.Stderr, "  Contacts: %d .vcf files\n", len(disc.vcfFiles))
		}
		if len(disc.icsFiles) > 0 {
			fmt.Fprintf(os.Stderr, "  Calendar: %d .ics files\n", len(disc.icsFiles))
		}

		if !dirYes {
			fmt.Fprint(os.Stderr, "Proceed? [Y/n] ")
			reader := bufio.NewReader(os.Stdin)
			line, _ := reader.ReadString('\n')
			line = strings.TrimSpace(strings.ToLower(line))
			if line != "" && line != "y" && line != "yes" {
				return fmt.Errorf("aborted by user")
			}
		}

		ctx := context.Background()

		// Contacts and calendars first: a login that fails then stops the
		// import before any mail is copied.
		if err := importWebFiles(logger, disc); err != nil {
			return err
		}

		// Import mail.
		hasMail := len(disc.mboxFiles) > 0 || emlCount > 0 || len(disc.maildirs) > 0
		if hasMail {
			state, err := importer.NewState(stateFile)
			if err != nil {
				return err
			}

			im := importer.NewImporter(importer.Config{
				Host:     dstHost,
				Port:     dstPort,
				TLS:      dstTLS,
				Insecure: dstInsecure,
				User:     dstUser,
				Pass:     dstPass,
			}, state, logger)
			im.SetDryRun(dryRun)

			// Import mbox files.
			for _, mboxPath := range disc.mboxFiles {
				folder := folderFromPath(mboxPath, rootDir)
				logger.Info("importing mbox", "file", mboxPath, "folder", folder)
				src := importer.NewMboxSource([]string{mboxPath}, folder)
				if err := im.Import(ctx, src); err != nil {
					return fmt.Errorf("importing mbox %s: %w", mboxPath, errors.Join(err, src.Close()))
				}
				if err := src.Close(); err != nil {
					return fmt.Errorf("closing mbox source %s: %w", mboxPath, err)
				}
			}

			// Import EML files grouped by folder.
			for folder, files := range disc.emlByFolder {
				logger.Info("importing eml files", "folder", folder, "count", len(files))
				src := importer.NewEMLSource(files, folder)
				if err := im.Import(ctx, src); err != nil {
					return fmt.Errorf("importing eml folder %s: %w", folder, errors.Join(err, src.Close()))
				}
				if err := src.Close(); err != nil {
					return fmt.Errorf("closing eml source %s: %w", folder, err)
				}
			}

			// Import Maildir directories.
			for _, mdPath := range disc.maildirs {
				logger.Info("importing maildir", "path", mdPath)
				src := importer.NewMaildirSource(mdPath)
				if err := im.Import(ctx, src); err != nil {
					return fmt.Errorf("importing maildir %s: %w", mdPath, errors.Join(err, src.Close()))
				}
				if err := src.Close(); err != nil {
					return fmt.Errorf("closing maildir source %s: %w", mdPath, err)
				}
			}
		}

		logger.Info("directory import complete")
		return nil
	},
}

func init() {
	f := directoryCmd.Flags()
	f.StringVar(&dirWebURL, "web-url", "https://localhost:8080", "Web API base URL for contacts/calendar import")
	f.StringVar(&dirWebCAFile, "web-ca-file", "", "PEM file with the certificate authority of the web server, for a self-signed certificate")
	f.BoolVar(&dirMailOnly, "mail-only", false, "Import only mail files")
	f.BoolVar(&dirContactOnly, "contacts-only", false, "Import only contact files")
	f.BoolVar(&dirCalOnly, "calendar-only", false, "Import only calendar files")
	f.BoolVar(&dirYes, "yes", false, "Skip confirmation prompt")
}

// scanDirectory walks the directory tree and classifies files.
func scanDirectory(root string) (*discovery, error) {
	disc := &discovery{
		emlByFolder: make(map[string][]string),
	}

	// Track directories we have already claimed as Maildir roots so we
	// don't also pick up individual .eml-like files inside them.
	maildirRoots := map[string]bool{}

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Detect Maildir directories: a directory containing cur/ or new/.
		if info.IsDir() {
			if isMaildir(path) {
				disc.maildirs = append(disc.maildirs, path)
				maildirRoots[path] = true
				return filepath.SkipDir
			}
			return nil
		}

		// A link or a device in the tree could stand for any file of the
		// person running the import.
		if !info.Mode().IsRegular() {
			return nil
		}

		// Skip files inside already-claimed Maildir trees.
		for md := range maildirRoots {
			if strings.HasPrefix(path, md+string(filepath.Separator)) {
				return nil
			}
		}

		ext := strings.ToLower(filepath.Ext(path))
		switch ext {
		case ".mbox", ".mbx":
			disc.mboxFiles = append(disc.mboxFiles, path)
		case ".eml":
			folder := folderFromPath(path, root)
			disc.emlByFolder[folder] = append(disc.emlByFolder[folder], path)
		case ".vcf":
			disc.vcfFiles = append(disc.vcfFiles, path)
		case ".ics":
			disc.icsFiles = append(disc.icsFiles, path)
		}

		return nil
	})

	return disc, err
}

// isMaildir returns true if dir contains a "cur" or "new" subdirectory,
// which is the standard Maildir layout.
func isMaildir(dir string) bool {
	for _, sub := range []string{"cur", "new"} {
		if importer.IsRealDir(filepath.Join(dir, sub)) {
			return true
		}
	}
	return false
}

// folderFromPath derives a mail folder name from a file path relative to root.
// If the file is directly in root, returns "INBOX".
func folderFromPath(filePath, root string) string {
	rel, err := filepath.Rel(root, filepath.Dir(filePath))
	if err != nil || rel == "." {
		return "INBOX"
	}
	// Convert path separators to IMAP hierarchy separator.
	return strings.ReplaceAll(rel, string(filepath.Separator), "/")
}

// webClient returns the HTTP client for the web uploads. It verifies the
// server's certificate, against caFile as well when that is set, and refuses a
// base URL that would send the password in the clear to another computer unless
// insecure accepts that.
func webClient(baseURL, caFile string, insecure bool) (*http.Client, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("web URL: %w", err)
	}
	switch {
	case base.Scheme == "https":
	case base.Scheme != "http":
		return nil, fmt.Errorf("web URL %q is neither https nor http", baseURL)
	case !insecure && !isLoopbackHost(base.Hostname()):
		return nil, fmt.Errorf("web URL %q would send the password without encryption: use https, or pass --dst-insecure to accept that", baseURL)
	}

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(filepath.Clean(caFile))
		if err != nil {
			return nil, fmt.Errorf("reading the CA file: %w", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificate in %s", caFile)
		}
		tlsConfig.RootCAs = roots
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("creating cookie jar: %w", err)
	}
	return &http.Client{
		Transport: &http.Transport{TLSClientConfig: tlsConfig},
		Jar:       jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != base.Scheme || req.URL.Host != base.Host {
				return fmt.Errorf("the server redirected to another address, %s://%s", req.URL.Scheme, req.URL.Host)
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		},
	}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// importWebFiles uploads the contact and calendar files through the web
// interface, the only way in for them.
func importWebFiles(logger *slog.Logger, disc *discovery) error {
	if len(disc.vcfFiles)+len(disc.icsFiles) == 0 {
		return nil
	}
	var web *webSession
	if !dryRun {
		var err error
		if web, err = webLogin(dirWebURL, dstUser, dstPass); err != nil {
			return fmt.Errorf("web login for contacts and calendars: %w", err)
		}
	}
	for _, kind := range []struct {
		name, path, field string
		files             []string
	}{
		{"contacts", "/contacts/import", "vcf", disc.vcfFiles},
		{"calendar", "/calendar/import", "ics", disc.icsFiles},
	} {
		for _, file := range kind.files {
			if dryRun {
				logger.Info("dry-run: would import "+kind.name, "file", file)
				continue
			}
			partial, err := web.uploadFile(kind.path, kind.field, file)
			if err != nil {
				return fmt.Errorf("importing %s %s: %w", kind.name, file, err)
			}
			if partial {
				logger.Warn("imported "+kind.name+", but some entries were left out", "file", filepath.Base(file))
				continue
			}
			logger.Info("imported "+kind.name, "file", filepath.Base(file))
		}
	}
	return nil
}

// Names the web interface uses: the session cookie, the cookie of a login that
// still needs a second factor, and the header with the CSRF token.
const (
	webSessionCookie = "bongo_session"
	webPendingCookie = "bongo_2fa_pending"
	webCSRFHeader    = "X-CSRF-Token"
)

// webSession is a signed-in session of the web interface.
type webSession struct {
	client  *http.Client
	baseURL string
	csrf    string
}

// webLogin signs in to the web interface and reads the token its forms carry.
// The login page answers 200 to a wrong password too, so only the session
// cookie says that it worked.
func webLogin(baseURL, user, pass string) (*webSession, error) {
	client, err := webClient(baseURL, dirWebCAFile, dstInsecure)
	if err != nil {
		return nil, err
	}
	baseURL = strings.TrimRight(baseURL, "/")

	form := url.Values{"email": {user}, "password": {pass}}
	resp, err := client.PostForm(baseURL+"/login", form)
	if err != nil {
		return nil, fmt.Errorf("login request: %w", err)
	}
	if err := resp.Body.Close(); err != nil {
		return nil, fmt.Errorf("login request: %w", err)
	}
	switch cookies := cookieNames(client, baseURL); {
	case resp.StatusCode >= 400:
		return nil, fmt.Errorf("login failed (HTTP %d)", resp.StatusCode)
	case cookies[webPendingCookie]:
		return nil, errors.New("the account uses two-factor authentication, which this tool cannot answer; import the files on the Contacts and Calendar pages, and the mail with --mail-only")
	case !cookies[webSessionCookie]:
		return nil, errors.New("login failed: wrong user name or password")
	}

	s := &webSession{client: client, baseURL: baseURL}
	if s.csrf, err = s.readCSRFToken(); err != nil {
		return nil, err
	}
	return s, nil
}

func cookieNames(client *http.Client, baseURL string) map[string]bool {
	names := map[string]bool{}
	if u, err := url.Parse(baseURL); err == nil {
		for _, c := range client.Jar.Cookies(u) {
			names[c.Name] = true
		}
	}
	return names
}

// maxWebPage bounds how much of a page is read to find the token.
const maxWebPage = 8 << 20

// readCSRFToken takes the token from the page the uploads belong to. Every page
// has it in the hx-headers attribute of its body.
func (s *webSession) readCSRFToken() (string, error) {
	const page = "/contacts"
	resp, err := s.client.Get(s.baseURL + page)
	if err != nil {
		return "", fmt.Errorf("opening the contacts page: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != page {
		return "", fmt.Errorf("the server did not open the contacts page (HTTP %d at %s); sign in with a browser to see what it asks for", resp.StatusCode, resp.Request.URL.Path)
	}
	z := html.NewTokenizer(io.LimitReader(resp.Body, maxWebPage))
	for z.Next() != html.ErrorToken {
		tok := z.Token()
		if tok.Data != "body" {
			continue
		}
		for _, a := range tok.Attr {
			var headers map[string]string
			if a.Key == "hx-headers" && json.Unmarshal([]byte(a.Val), &headers) == nil && headers[webCSRFHeader] != "" {
				return headers[webCSRFHeader], nil
			}
		}
	}
	return "", errors.New("no CSRF token on the contacts page; is this a Bongo server of the same version?")
}

// uploadOutcomes is what the server says after an upload, in the flash key of
// its redirect: whether entries were left out. Any other answer is a failure.
var uploadOutcomes = map[string]bool{
	"contacts-imported":              false,
	"contacts-imported-some-skipped": true,
	"events-imported":                false,
	"events-imported-some-failed":    true,
}

// uploadFile sends a file as a multipart form upload. partial reports that the
// server left some of its entries out.
func (s *webSession) uploadFile(path, fieldName, filePath string) (partial bool, err error) {
	f, err := importer.OpenRegular(filePath)
	if err != nil {
		return false, fmt.Errorf("opening %s: %w", filePath, err)
	}
	defer f.Close()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile(fieldName, filepath.Base(filePath))
	if err != nil {
		return false, fmt.Errorf("creating form file: %w", err)
	}
	if _, err := io.Copy(part, f); err != nil {
		return false, fmt.Errorf("copying file data: %w", err)
	}
	if err := writer.Close(); err != nil {
		return false, fmt.Errorf("closing multipart writer: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, s.baseURL+path, &buf)
	if err != nil {
		return false, fmt.Errorf("upload request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set(webCSRFHeader, s.csrf)

	// The answer is in the redirect itself, not in the page it leads to.
	client := *s.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("upload request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusSeeOther {
		return false, fmt.Errorf("the server refused the file (HTTP %d)", resp.StatusCode)
	}
	loc, err := resp.Location()
	if err != nil {
		return false, fmt.Errorf("upload answer: %w", err)
	}
	flash := loc.Query().Get("flash")
	partial, ok := uploadOutcomes[flash]
	if !ok {
		return false, fmt.Errorf("the server did not import the file (%s %s)", loc.Path, flash)
	}
	return partial, nil
}
