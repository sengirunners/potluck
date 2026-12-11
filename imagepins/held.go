package imagepins

import (
	"encoding/json"
	"slices"
	"strings"
)

// HeldArgs are the OCI CLI's arguments that print the repository digests
// its engine holds image (a name@sha256 pin) under. A digest names the
// bytes, so an engine that lists the pin itself holds that image, however
// it came there (a pull, or a docker load of an archive whose index names
// the pin's repository, on Docker's containerd image store).
func HeldArgs(image string) []string {
	return []string{"image", "inspect", "--format", "{{json .RepoDigests}}", "--", image}
}

// Held reads HeldArgs' output: whether it lists image itself.
func Held(stdout, image string) bool {
	var digests []string
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &digests) != nil {
		return false
	}
	return slices.Contains(digests, image)
}
