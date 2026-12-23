package cmd

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jyablonski/arc/internal/arcerrs"
	"github.com/jyablonski/arc/internal/output"
	"github.com/jyablonski/arc/internal/shell"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

var dockerCmd = &cobra.Command{
	Use:   "docker",
	Short: "Docker helpers",
}

var dockerCleanYes bool

var dockerCleanCmd = &cobra.Command{
	Use:   "clean",
	Short: "Clean Docker resources (images, containers, volumes)",
	Long: `Prune Docker images, containers, and volumes to free up disk space.

Removes every image no container uses, all stopped containers, and unused
anonymous volumes. Asks first; pass --yes to skip the question.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !run.CommandExists("docker") {
			return shell.NewErrToolNotAvailable("docker")
		}

		output.Title("arc docker clean", "")
		if !dockerCleanYes {
			ok, err := confirmDockerClean(cmd.InOrStdin())
			if err != nil {
				return err
			}
			if !ok {
				output.Summary(output.GlyphInfo, "nothing removed")
				return nil
			}
		}
		prunes := []struct {
			kind string
			args []string
		}{
			{"images", []string{"image", "prune", "-af"}},
			{"containers", []string{"container", "prune", "-f"}},
			{"volumes", []string{"volume", "prune", "-f"}},
		}
		// A failed prune does not stop the others or fail the command.
		failed := 0
		for _, p := range prunes {
			out, err := run.Run("docker", p.args...)
			if err != nil {
				failed++
				output.Warning(fmt.Sprintf("%s not pruned: %v", p.kind, err))
				continue
			}
			output.Success(p.kind + " pruned" + dockerReclaimed(out))
		}

		if failed > 0 {
			output.Summary(output.GlyphWarn, fmt.Sprintf("%d of %d prunes failed", failed, len(prunes)))
			return nil
		}
		output.Summary(output.GlyphOK, "docker cleanup complete")
		return nil
	},
}

// confirmDockerClean names what goes before asking. Enter means no.
func confirmDockerClean(in io.Reader) (bool, error) {
	output.Info("removes all unused images, stopped containers, and unused anonymous volumes")
	fmt.Printf("  Continue? %s ", output.StyleFor(os.Stdout).Cyan("[y/N]"))
	response, err := bufio.NewReader(in).ReadString('\n')
	// Only a terminal echoes the newline that ends the prompt line.
	if f, ok := in.(*os.File); !ok || !isatty.IsTerminal(f.Fd()) {
		fmt.Println()
	}
	if err != nil && response == "" {
		return false, arcerrs.ErrDockerCleanUnconfirmed
	}
	switch strings.ToLower(strings.TrimSpace(response)) {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}

// dockerReclaimed pulls the freed size out of a prune's output, e.g.
// "Total reclaimed space: 1.2GB" becomes " (1.2GB)".
func dockerReclaimed(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if size, ok := strings.CutPrefix(strings.TrimSpace(line), "Total reclaimed space:"); ok {
			return " (" + strings.TrimSpace(size) + ")"
		}
	}
	return ""
}

func init() {
	dockerCleanCmd.Flags().BoolVarP(&dockerCleanYes, "yes", "y", false, "Remove without asking")
	dockerCmd.AddCommand(dockerCleanCmd)
	rootCmd.AddCommand(dockerCmd)
}
