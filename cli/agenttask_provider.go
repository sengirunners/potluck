package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

// Validate the mode before reading a prompt, credentials or placing a guest.
func (o agentTaskOptions) checkProvider(cmd *cobra.Command, provider string) error {
	f := cmd.Flags()
	if o.adapter.LocalProvider == "" {
		if f.Changed("local-provider") {
			return fmt.Errorf("--local-provider is not supported by %s; nothing was placed", o.adapter.Name)
		}
		return nil
	}
	if provider != o.adapter.LocalProvider {
		return fmt.Errorf("%s requires --local-provider %s; nothing was placed", o.adapter.Name, o.adapter.LocalProvider)
	}
	for _, flag := range []string{"database", "secret-file", "secret-name", "cooperative-proxy", "proxy-download-mbit", "proxy-allow-host"} {
		if f.Changed(flag) {
			return fmt.Errorf("--%s is not supported with --local-provider; nothing was placed", flag)
		}
	}
	if o.image == "" {
		return fmt.Errorf("--local-provider requires --image with an in-guest Responses server; nothing was placed")
	}
	return nil
}
