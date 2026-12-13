package cli

import (
	"errors"
	"strings"
)

// Agent output is untrusted. These hints never drive retries or change job status.
func (r agentTaskResult) diagnostic(err error, stderr []string) string {
	var delivery *credentialDeliveryError
	if errors.As(err, &delivery) {
		return "credential_delivery_failed"
	}
	if r.Agent != "claude" || r.State != "exited" || r.Exit == nil || *r.Exit != 1 {
		return ""
	}
	for _, stream := range [][]string{r.Last, stderr} {
		for _, line := range stream {
			switch strings.TrimSpace(line) {
			case "Not logged in · Please run /login", "Not logged in. Please run /login":
				return "agent_reported_not_logged_in"
			}
		}
	}
	return ""
}
