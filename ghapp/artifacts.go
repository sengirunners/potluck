package ghapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Artifact is one GitHub Actions artifact as the Artifacts API names it
// ("List workflow run artifacts",
// https://docs.github.com/en/rest/actions/artifacts#list-workflow-run-artifacts).
// Digest is the sha256 of the artifact's zip, as GitHub answers it
// ("sha256:<hex>").
type Artifact struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Size      int64     `json:"size_in_bytes"`
	Digest    string    `json:"digest"`
	Expired   bool      `json:"expired"`
	ExpiresAt time.Time `json:"expires_at"`
	Run       struct {
		ID int64 `json:"id"`
	} `json:"workflow_run"`
}

// ErrArtifactGone is GitHub saying an artifact (or its run) is not there
// any more: expired, deleted, or never was.
var ErrArtifactGone = errors.New("ghapp: the artifact is gone")

// RunArtifact is the artifact named name of run runID of repo, read with
// tok (an installation token for repo with actions read): ErrArtifactGone
// when the run has none of that name, or it expired.
func (c *Client) RunArtifact(ctx context.Context, tok Token, repo string, runID int64, name string) (Artifact, error) {
	if err := validRepo(repo); err != nil {
		return Artifact{}, err
	}
	if runID <= 0 || name == "" {
		return Artifact{}, errors.New("ghapp: an artifact needs a run id and a name")
	}
	var r struct {
		Artifacts []Artifact `json:"artifacts"`
	}
	path := "/repos/" + repo + "/actions/runs/" + strconv.FormatInt(runID, 10) + "/artifacts?per_page=100&name=" + url.QueryEscape(name)
	err := c.retry(ctx, func() (http.Header, error) {
		return callH(ctx, c.strict, http.MethodGet, c.api, path, tok.value, nil, &r, http.StatusOK)
	})
	if NotFound(err) {
		return Artifact{}, ErrArtifactGone
	}
	if err != nil {
		return Artifact{}, err
	}
	for _, a := range r.Artifacts {
		if a.Name == name && a.Run.ID == runID {
			if a.Expired {
				return Artifact{}, ErrArtifactGone
			}
			return a, nil
		}
	}
	return Artifact{}, ErrArtifactGone
}

// ArtifactZip asks for artifact id's zip of repo with tok and answers where
// GitHub sends the caller (the redirect's Location: a short-lived signed URL
// of its blob storage), never following it. The location is a secret: it is
// never put in an error. ErrArtifactGone when GitHub answers 404 or 410.
//
// "Download an artifact",
// https://docs.github.com/en/rest/actions/artifacts#download-an-artifact.
func (c *Client) ArtifactZip(ctx context.Context, tok Token, repo string, id int64) (string, error) {
	if err := validRepo(repo); err != nil {
		return "", err
	}
	if id <= 0 {
		return "", errors.New("ghapp: an artifact id must be positive")
	}
	path := "/repos/" + repo + "/actions/artifacts/" + strconv.FormatInt(id, 10) + "/zip"
	var loc string
	err := c.retry(ctx, func() (http.Header, error) {
		h, _, err := callHdr(ctx, c.strict, http.MethodGet, c.api, path, tok.value, nil, nil, nil, http.StatusFound)
		if err == nil {
			loc = h.Get("Location")
		}
		return h, err
	})
	var se *statusError
	if errors.As(err, &se) && (se.status == http.StatusNotFound || se.status == http.StatusGone) {
		return "", ErrArtifactGone
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(loc) == "" {
		return "", fmt.Errorf("github GET %s: the redirect names no location", path)
	}
	return loc, nil
}
