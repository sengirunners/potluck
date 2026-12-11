package runtarget_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/ghapp"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/runtarget"
)

// sourceRepo is the repository the test manifest's project names.
const sourceRepo = "example-org/example-app"

// fakeGitHub is GitHub's API for one App installation on sourceRepo, and
// its blob store: the artifacts' zips behind short-lived signed links.
type fakeGitHub struct {
	api, blob *httptest.Server
	mu        sync.Mutex
	arts      map[int64]*fakeArtifact
	nextID    int64
	mints     int
	revokes   int
	tokens    []string
	sigs      []string
	used      map[string]bool
	gets      int // requests the blob store served bytes to
	fulls     int // of them, whole-zip answers
	// linkLife is how long a link is good for; dropEvery, when set, cuts the
	// connection after that many bytes; zipFails makes the zip endpoint
	// answer 500.
	linkLife  time.Duration
	dropEvery int
	zipFails  bool
}

type fakeArtifact struct {
	id, run int64
	name    string
	zip     []byte
	digest  string // sha256 GitHub names (the zip's, unless a test lies)
	gone    bool
}

var testKey = sync.OnceValue(func() []byte {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
})

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{arts: map[int64]*fakeArtifact{}, nextID: 1000, used: map[string]bool{}, linkLife: 20 * time.Second}
	g.api = httptest.NewServer(http.HandlerFunc(g.serveAPI))
	g.blob = httptest.NewTLSServer(http.HandlerFunc(g.serveBlob))
	t.Cleanup(func() { g.api.Close(); g.blob.Close() })
	return g
}

// repoToken is the broker's RepoToken over this fake: sourceRepo only.
func (g *fakeGitHub) repoToken(ctx context.Context, _, repo string) (*ghapp.Client, ghapp.Token, error) {
	if repo != sourceRepo {
		return nil, ghapp.Token{}, api.Errorf(api.CodeBadRequest, "%s is not connected to this pool", repo)
	}
	cl, err := ghapp.New(ghapp.Config{AppID: 1, PrivateKeyPEM: testKey(), APIURL: g.api.URL, HTTP: g.api.Client(),
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		return nil, ghapp.Token{}, err
	}
	tok, err := cl.MintToken(ctx, 1, repo, ghapp.Perms{"actions": "read", "metadata": "read"})
	return cl, tok, err
}

// client is a lender's download client trusting the blob store, letting
// loopback through (the guard refuses it otherwise).
func (g *fakeGitHub) client() *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(g.blob.Certificate())
	return runtarget.GuardedClient(func(ip net.IP) bool { return ip.IsLoopback() }, &tls.Config{RootCAs: pool})
}

// publish adds an artifact holding zip to run run.
func (g *fakeGitHub) publish(run int64, name string, zip []byte) *fakeArtifact {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nextID++
	sum := sha256.Sum256(zip)
	a := &fakeArtifact{id: g.nextID, run: run, name: name, zip: zip, digest: "sha256:" + hex.EncodeToString(sum[:])}
	g.arts[a.id] = a
	return a
}

func (g *fakeGitHub) counts() (mints, revokes int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mints, g.revokes
}

func (g *fakeGitHub) serveAPI(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/1/access_tokens":
		var in struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.mints++
		tok := fmt.Sprintf("ghs_SECRETTOKEN%04d", g.mints)
		g.tokens = append(g.tokens, tok)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions": in.Permissions, "repository_selection": "selected", "repositories": []map[string]string{{"full_name": sourceRepo}}})
	case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
		g.revokes++
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/"+sourceRepo+"/actions/runs/"):
		rest := strings.TrimPrefix(r.URL.Path, "/repos/"+sourceRepo+"/actions/runs/")
		run, _ := strconv.ParseInt(strings.TrimSuffix(rest, "/artifacts"), 10, 64)
		var list []map[string]any
		for _, a := range g.arts {
			if a.run == run && a.name == r.URL.Query().Get("name") {
				list = append(list, map[string]any{"id": a.id, "name": a.name, "size_in_bytes": len(a.zip), "digest": a.digest,
					"expired": a.gone, "expires_at": time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339),
					"workflow_run": map[string]any{"id": a.run}})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(list), "artifacts": list})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/"+sourceRepo+"/actions/artifacts/"):
		id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"+sourceRepo+"/actions/artifacts/"), "/zip"), 10, 64)
		a := g.arts[id]
		switch {
		case g.zipFails:
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
		case a == nil || a.gone:
			http.Error(w, `{"message":"Artifact has expired"}`, http.StatusGone)
		default:
			sig := fmt.Sprintf("SECRETSIG%04d", len(g.sigs))
			g.sigs = append(g.sigs, sig)
			se := time.Now().Add(g.linkLife).UTC().Format(time.RFC3339)
			w.Header().Set("Location", fmt.Sprintf("%s/blob/%d?se=%s&sig=%s", g.blob.URL, id, se, sig))
			w.WriteHeader(http.StatusFound)
		}
	default:
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}
}

func (g *fakeGitHub) serveBlob(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/blob/"), 10, 64)
	a, sig := g.arts[id], r.URL.Query().Get("sig")
	se, err := time.Parse(time.RFC3339, r.URL.Query().Get("se"))
	reused := g.used[sig]
	g.used[sig] = true
	drop := g.dropEvery
	g.mu.Unlock()
	if a == nil || sig == "" || reused || err != nil || time.Now().After(se) || r.Header.Get("Authorization") != "" {
		http.Error(w, "AuthenticationFailed", http.StatusForbidden)
		return
	}
	etag := fmt.Sprintf(`"0x%d"`, a.id)
	if m := r.Header.Get("If-Match"); m != "" && m != etag {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	body, code := a.zip, http.StatusOK
	w.Header().Set("ETag", etag)
	if rg := r.Header.Get("Range"); rg != "" {
		var from int
		if _, err := fmt.Sscanf(rg, "bytes=%d-", &from); err != nil || from >= len(a.zip) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		body, code = a.zip[from:], http.StatusPartialContent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(a.zip)-1, len(a.zip)))
	}
	g.mu.Lock()
	g.gets++
	if code == http.StatusOK {
		g.fulls++
	}
	g.mu.Unlock()
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	if drop > 0 && len(body) > drop {
		_, _ = w.Write(body[:drop])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // the connection drops mid-body
	}
	_, _ = w.Write(body)
}

// imageZip is an artifact zip as the publish workflow makes it: image.tar
// holding an OCI index that names image (a docker save of it) and pad bytes
// of layer. index overrides the index's digest when set; noTar leaves
// image.tar out.
func imageZip(t *testing.T, image string, pad int, index string, noTar bool) []byte {
	t.Helper()
	return taggedZip(t, image, "test", pad, index, noTar)
}

// taggedZip is imageZip with its archive's tag named.
func taggedZip(t *testing.T, image, tag string, pad int, index string, noTar bool) []byte {
	t.Helper()
	name, digest, _ := strings.Cut(image, "@")
	if index != "" {
		digest = index
	}
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	add := func(n string, b []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	layer := make([]byte, pad)
	_, _ = rand.Read(layer)
	add("blobs/sha256/layer", layer)
	add("index.json", []byte(fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.index.v1+json","digest":"%s","size":1,"annotations":{"io.containerd.image.name":"%s:%s"}}]}`, digest, name, tag)))
	add("manifest.json", []byte(fmt.Sprintf(`[{"Config":"blobs/sha256/c","RepoTags":["%s:%s"],"Layers":["blobs/sha256/layer"]}]`, name, tag)))
	add("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	entry := "image.tar"
	if noTar {
		entry = "other.tar"
	}
	w, err := zw.CreateHeader(&zip.FileHeader{Name: entry, Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(tb.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return zb.Bytes()
}

// overlongZip is image's zip with image.tar's header understating its size:
// the declared bytes are the whole archive, and extra more follow.
func overlongZip(t *testing.T, image string, extra int) []byte {
	t.Helper()
	src := imageZip(t, image, 4096, "", false)
	zr, err := zip.NewReader(bytes.NewReader(src), int64(len(src)))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	tb, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	data := append(slices.Clone(tb), make([]byte, extra)...)
	_, _ = rand.Read(data[len(tb):])
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	w, err := zw.CreateRaw(&zip.FileHeader{Name: "image.tar", Method: zip.Store, CRC32: crc32.ChecksumIEEE(tb),
		CompressedSize64: uint64(len(data)), UncompressedSize64: uint64(len(tb))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return zb.Bytes()
}
