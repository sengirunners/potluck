package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sengirunners/potluck/agenttasks"
	"github.com/sengirunners/potluck/computeapi"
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
		// The same value to the same box under the same name: sent again
		// while the pool does not answer, it is the same call.
		err := box.away.do(ctx, func(ctx context.Context) error {
			_, err := computeclient.SetRunTargetSecrets(ctx, box.c, box.target, box.id, protocol.BoxSecretsArgs{Secrets: map[string]string{name: value}})
			return err
		})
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

// leaseCredentialName is the file name a leased credential takes in the box:
// the adapter's own first credential, the one its descriptor setting reads.
// --lease sends nothing, so it excludes the flags that name what to send.
func leaseCredentialName(ad agenttasks.Adapter, file, name string) (string, error) {
	switch {
	case ad.LocalProvider != "" || len(ad.Secrets) == 0:
		return "", fmt.Errorf("--lease: %s takes no credential", ad.Name)
	case file != "" || name != "":
		return "", errors.New("--lease asks the pool for the credential: give it without --secret-file or --secret-name")
	}
	return ad.Secrets[0], nil
}

// leaseAgentCredential asks the pool to lease the agent's credential into the
// box (provider-lease, scope box). The pool delivers it into the box's secrets
// directory, where the entry opens it on a descriptor; the answer names the
// lease, never the value. Sent again while the pool does not answer, the same
// request for the same box and name is answered, from the issuer's memory,
// with what the box holds; a home that restarted meanwhile has forgotten it
// and leases anew, into the same file. A refusal (the backend's own code)
// ends the task at once.
func leaseAgentCredential(ctx context.Context, box daemonBox, timing *jobTiming, handle string, ad agenttasks.Adapter, model string) error {
	step := time.Now()
	err := box.away.do(ctx, func(ctx context.Context) error {
		_, err := computeclient.IssueSecret(ctx, box.c, computeapi.IssueSecretRequest{Box: handle, Kind: computeapi.SecretKindProviderLease,
			Name: ad.Secrets[0], Provider: ad.Name, Model: model})
		return err
	})
	timing.startStep("secrets", step)
	if err != nil {
		return &credentialDeliveryError{err}
	}
	return nil
}
