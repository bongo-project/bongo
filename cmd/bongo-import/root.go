package main

import (
	"github.com/spf13/cobra"
)

var (
	dstHost     string
	dstPort     int
	dstTLS      bool
	dstInsecure bool
	dstUser     string
	dstPass     string
	dstPassFile string
	stateFile   string
	dryRun      bool
)

var rootCmd = &cobra.Command{
	Use:   "bongo-import",
	Short: "Import email into bongo-go from various sources",
	Long: `bongo-import migrates email into a bongo-go server via IMAP APPEND.

Supported sources:
  imap         Import from another IMAP server
  mbox         Import from mbox files
  maildir      Import from Maildir directories
  eml          Import from individual .eml files
  thunderbird  Auto-discover and import Thunderbird local folders
  directory    Recursively scan a directory for mail, contacts, and calendar files

All messages are written to the destination via IMAP APPEND, preserving
flags, folders, and internal dates.

Passwords are asked for in a terminal. Otherwise they come from
--dst-pass-file and --src-pass-file, or from the environment variables
BONGO_IMPORT_DST_PASS and BONGO_IMPORT_SRC_PASS.`,
}

func init() {
	pf := rootCmd.PersistentFlags()
	pf.StringVar(&dstHost, "dst-host", "localhost", "Destination IMAP hostname")
	pf.IntVar(&dstPort, "dst-port", 1143, "Destination IMAP port")
	pf.BoolVar(&dstTLS, "dst-tls", false, "Use TLS from the start for the destination; without it STARTTLS is required, except on this computer")
	pf.BoolVar(&dstInsecure, "dst-insecure", false, "Send the destination password without encryption to another computer")
	pf.StringVar(&dstUser, "dst-user", "", "Destination username (required)")
	addPassFlags(pf, "dst", "Destination", &dstPass, &dstPassFile)
	pf.StringVar(&stateFile, "state", "", "Path to JSON state file for resume")
	pf.BoolVar(&dryRun, "dry-run", false, "List what would be imported without writing")

	rootCmd.AddCommand(imapCmd)
	rootCmd.AddCommand(mboxCmd)
	rootCmd.AddCommand(maildirCmd)
	rootCmd.AddCommand(emlCmd)
	rootCmd.AddCommand(thunderbirdCmd)
	rootCmd.AddCommand(directoryCmd)
}
