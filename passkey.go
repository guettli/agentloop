package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/webui/store"
)

// newPasskeyCmd implements: agentloop passkey {list|approve|reject|delete}
//
// It manages the Web UI credential store on disk so the operator does not
// need a running serve process to approve registrations.
//
// The --repo-data flag is declared on the parent as a persistent flag so
// every child subcommand inherits it with a single declaration.
func newPasskeyCmd() *cobra.Command {
	var dataDir, configDB string
	cmd := &cobra.Command{
		Use:           "passkey",
		Short:         "Manage Web UI passkey registrations",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return fmt.Errorf("passkey: subcommand required (list|approve|reject|delete)")
		},
	}
	cmd.PersistentFlags().StringVar(&dataDir, "repo-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	cmd.PersistentFlags().StringVar(&configDB, "config-db", "", "path to the config SQLite database, which holds the Web UI store; default: "+configDBFlagHelp)

	// passkeyStore resolves the credential store from the inherited flags.
	// Each child re-reads them via the closure so a child's RunE sees the
	// values the user actually passed (after cobra parsed them). The store
	// lives in the config DB (agentloop#1516 C3), safe to open next to a
	// running daemon (WAL). The caller must call the returned close func.
	passkeyStore := func() (*store.Store, func(), error) {
		resolvedData, err := resolveDataDir(dataDir)
		if err != nil {
			return nil, nil, err
		}
		dbPath, err := resolveConfigDBPath(configDB)
		if err != nil {
			return nil, nil, err
		}
		db, err := configdb.Open(dbPath)
		if err != nil {
			return nil, nil, fmt.Errorf("passkey: open --config-db %q: %w", dbPath, err)
		}
		s, err := openWebUIStore(resolvedData, db)
		if err != nil {
			_ = db.Close()
			return nil, nil, err
		}
		return s, func() { _ = db.Close() }, nil
	}

	cmd.AddCommand(
		&cobra.Command{
			Use:           "list",
			Short:         "List pending registrations and approved users",
			Args:          cobra.NoArgs,
			SilenceUsage:  true,
			SilenceErrors: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, done, err := passkeyStore()
				if err != nil {
					return err
				}
				defer done()
				return passkeyList(os.Stdout, s)
			},
		},
		&cobra.Command{
			Use:           "approve <username>",
			Short:         "Approve a pending registration",
			Args:          cobra.ExactArgs(1),
			SilenceUsage:  true,
			SilenceErrors: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, done, err := passkeyStore()
				if err != nil {
					return err
				}
				defer done()
				return passkeyApprove(os.Stdout, s, args[0])
			},
		},
		&cobra.Command{
			Use:           "reject <username>",
			Short:         "Reject a pending registration",
			Args:          cobra.ExactArgs(1),
			SilenceUsage:  true,
			SilenceErrors: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, done, err := passkeyStore()
				if err != nil {
					return err
				}
				defer done()
				return passkeyReject(os.Stdout, s, args[0])
			},
		},
		&cobra.Command{
			Use:           "delete <username>",
			Short:         "Delete an approved user",
			Args:          cobra.ExactArgs(1),
			SilenceUsage:  true,
			SilenceErrors: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, done, err := passkeyStore()
				if err != nil {
					return err
				}
				defer done()
				return passkeyDelete(os.Stdout, s, args[0])
			},
		},
	)
	return cmd
}

// passkeyList prints both approved users and pending registrations. Pending
// entries lead so the operator sees the work that needs their action first.
func passkeyList(w io.Writer, s *store.Store) error {
	pending, err := s.ListPending()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Pending registrations (%d):\n", len(pending)); err != nil {
		return err
	}
	if len(pending) == 0 {
		if _, err := fmt.Fprintln(w, "  (none)"); err != nil {
			return err
		}
	}
	for _, p := range pending {
		if _, err := fmt.Fprintf(w, "  %s — %q, created %s, from %s\n",
			p.User.Name, p.User.DisplayName,
			p.CreatedAt.UTC().Format("2006-01-02 15:04:05 UTC"),
			p.RemoteAddr); err != nil {
			return err
		}
	}
	users, err := s.ListUsers()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "\nApproved users (%d):\n", len(users)); err != nil {
		return err
	}
	if len(users) == 0 {
		if _, err := fmt.Fprintln(w, "  (none)"); err != nil {
			return err
		}
	}
	for _, u := range users {
		if _, err := fmt.Fprintf(w, "  %s — %q, %d credential(s), created %s\n",
			u.Name, u.DisplayName, len(u.Credentials),
			u.CreatedAt.UTC().Format("2006-01-02 15:04:05 UTC")); err != nil {
			return err
		}
	}
	return nil
}

func passkeyApprove(w io.Writer, s *store.Store, name string) error {
	if err := store.ValidateUsername(name); err != nil {
		return err
	}
	u, err := s.Approve(name)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no pending registration for %q", name)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "approved %s (%q): %d credential(s)\n", u.Name, u.DisplayName, len(u.Credentials))
	return err
}

func passkeyReject(w io.Writer, s *store.Store, name string) error {
	if err := store.ValidateUsername(name); err != nil {
		return err
	}
	if err := s.RejectPending(name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("no pending registration for %q", name)
		}
		return err
	}
	_, err := fmt.Fprintf(w, "rejected pending registration for %s\n", name)
	return err
}

// passkeyDelete removes an *approved* user. The CLI is the operator's only
// way to take credentials out of circulation — there is no UI for it.
func passkeyDelete(w io.Writer, s *store.Store, name string) error {
	if err := store.ValidateUsername(name); err != nil {
		return err
	}
	if _, ok, err := s.GetUser(name); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("no approved user %q", name)
	}
	if err := s.DeleteUser(name); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "deleted user %s\n", name)
	return err
}
