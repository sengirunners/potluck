package cli

import (
	"context"
	"time"

	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/protocol"
)

type credentialDeliveryError struct{ cause error }

func (e *credentialDeliveryError) Error() string {
	return "deliver the agent credential through the box secrets door: " + e.cause.Error()
}
func (e *credentialDeliveryError) Unwrap() error { return e.cause }

func spawnAgentTask(ctx context.Context, box daemonBox, timing *jobTiming, argv []string, name, value string, timeoutS int, key string, starting func()) (string, error) {
	step := time.Now()
	if name != "" {
		_, err := computeclient.SetRunTargetSecrets(ctx, box.c, box.target, box.id, protocol.BoxSecretsArgs{Secrets: map[string]string{name: value}})
		timing.startStep("secrets", step)
		if err != nil {
			return "", &credentialDeliveryError{err}
		}
		step = time.Now()
	}
	defer timing.startStep("spawn", step)
	starting()
	return box.Spawn(ctx, argv, nil, timeoutS, key)
}
