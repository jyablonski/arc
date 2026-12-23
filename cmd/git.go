package cmd

import (
	"github.com/jyablonski/arc/internal/gitcleanup"
	"github.com/spf13/cobra"
)

var gitCmd = &cobra.Command{
	Use:   "git",
	Short: "Git repository helpers",
}

var gitCleanupCmd = &cobra.Command{
	Use:   "cleanup",
	Short: "Remove merged branches and prune remote references",
	Long: `Remove merged branches and prune remote references.
This should be run from within a Git repository.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return gitcleanup.Run()
	},
}

func init() {
	gitCmd.AddCommand(gitCleanupCmd)
	rootCmd.AddCommand(gitCmd)
}
