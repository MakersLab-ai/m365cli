package cli

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/MakersLab-ai/m365cli/internal/output"
)

// addFolderFlag registers --folder on list/search. Without it both commands
// stay mailbox-wide, exactly as before.
func addFolderFlag(cmd *cobra.Command, folder *string) {
	cmd.Flags().StringVar(folder, "folder", "",
		"only this folder: inbox|sentitems|drafts|deleteditems|archive|junkemail, a path like Inbox/Projekte/2026, or a folder id")
}

func newMailFoldersCmd() *cobra.Command {
	var mailbox string
	cmd := &cobra.Command{
		Use:   "folders",
		Short: "List the mailbox's folder tree (all levels, with path and counts)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, client, mbx, err := mailContext(mailbox)
			if err != nil {
				return err
			}
			data, err := client.Mail().Folders(cmd.Context(), mbx)
			if err != nil {
				return err
			}
			return emitData(data)
		},
	}
	cmd.Flags().StringVar(&mailbox, "mailbox", "", "mailbox to operate on (defaults to default_mailbox)")
	return cmd
}

// newMailMoveCmd is the only way this CLI changes where a message lives. There
// is deliberately no delete: "delete" means `mail move <id> --to deleteditems`.
func newMailMoveCmd() *cobra.Command {
	var mailbox, to string
	cmd := &cobra.Command{
		Use:   "move <message-id> --to <folder>",
		Short: "Move a message to another folder (to delete: --to deleteditems). The message gets a NEW id",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, client, mbx, err := mailContext(mailbox)
			if err != nil {
				return err
			}
			res, err := client.Mail().Move(cmd.Context(), mbx, args[0], to)
			if err != nil {
				return err
			}
			return output.WriteJSON(os.Stdout, map[string]any{
				"moved":          true,
				"mailbox":        mbx,
				"id":             res.ID,
				"previousId":     args[0],
				"destination":    to,
				"parentFolderId": res.ParentFolderID,
			})
		},
	}
	cmd.Flags().StringVar(&mailbox, "mailbox", "", "mailbox to operate on (defaults to default_mailbox)")
	cmd.Flags().StringVar(&to, "to", "", "target folder: inbox|sentitems|drafts|deleteditems|archive|junkemail, a path, or a folder id")
	_ = cmd.MarkFlagRequired("to")
	return cmd
}
