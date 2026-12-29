package cli

import (
	"context"
	"os"
	"strings"

	"github.com/loomx-ai/steward/internal/datadir"
	"github.com/loomx-ai/steward/internal/telemetry"
	"github.com/spf13/cobra"
)

type usageKey struct{}

func Execute(ctx context.Context, version string) error {
	StartReleaseCheck(ctx, version)
	root := NewRootCommand(version)
	var usage *telemetry.Client
	start := func(cmd *cobra.Command) {
		mode := os.Getenv("STEWARD_AUTH_MODE")
		if flag := cmd.Flag("auth-mode"); flag != nil {
			mode = flag.Value.String()
		}
		if strings.EqualFold(strings.TrimSpace(mode), "cloud") {
			return
		}
		directory, err := datadir.Path()
		if err == nil {
			usage = telemetry.Start(ctx, directory, version)
		}
	}
	root.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		start(cmd)
		cmd.SetContext(context.WithValue(cmd.Context(), usageKey{}, usage))
	}
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil && cmd == root && cmd.Flags().Changed("version") {
		start(cmd)
	}
	ReportSecurityAlerts(os.Stderr)
	usage.Close()
	return err
}

func NewRootCommand(version string) *cobra.Command {
	setLanguageFromEnvironment()
	cmd := &cobra.Command{
		Use:           "steward",
		Short:         tr("Discover, understand, and safely clean up cloud resources", "发现、理解并安全清理云资源"),
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newServerCommand(version))
	cmd.AddCommand(newUpdateCommand(version))
	cmd.AddCommand(newVersionCommand(version))
	localizeCobra(cmd)
	return cmd
}
