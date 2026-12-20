// Package update installs stable releases from the project's GitHub repository.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/ghcli"
)

const api = "https://api.github.com/repos/CapSOSkw/ghc-proxy-go/releases/"
const maxArchive = 64 << 20

type release struct {
	Tag        string `json:"tag_name"`
	Draft      bool
	Prerelease bool
	Assets     []asset
}

type asset struct {
	ID     int64
	Name   string
	Digest string
	Size   int64
}

// Parse only stable vX.Y.Z tags. Never accept a path, pre-release or downgrade.
func version(tag string) ([]int, error) {
	parts := strings.Split(strings.TrimPrefix(tag, "v"), ".")
	if len(parts) != 3 || !strings.HasPrefix(tag, "v") {
		return nil, errors.New("expected a stable vX.Y.Z release")
	}
	var nums []int
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || strconv.Itoa(n) != p {
			return nil, errors.New("invalid release version")
		}
		nums = append(nums, n)
	}
	return nums, nil
}

func (r release) newer(current string) (bool, error) {
	if r.Draft || r.Prerelease {
		return false, errors.New("expected a published stable release")
	}
	next, err := version(r.Tag)
	if err != nil {
		return false, err
	}
	if current == "dev" {
		return true, nil
	}
	prev, err := version(current)
	if err != nil {
		return false, err
	}
	return slices.Compare(next, prev) > 0, nil
}

func (r release) archive() (asset, error) {
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	name := "ghc-proxy-go_" + r.Tag + "_" + runtime.GOOS + "_" + runtime.GOARCH + ext
	for _, a := range r.Assets {
		if a.Name == name && a.ID > 0 && a.Size > 0 && a.Size <= maxArchive && strings.HasPrefix(a.Digest, "sha256:") {
			return a, nil
		}
	}
	return asset{}, errors.New("no verified release archive for this platform")
}

// The updater has separate repository permissions. Never use the Copilot login.
func repositoryToken(ctx context.Context) (string, error) {
	if s := strings.TrimSpace(os.Getenv("GHC_PROXY_GO_UPDATE_TOKEN")); s != "" {
		return s, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ghcli.Path(), "auth", "token", "--hostname", "github.com")
	cmd.Env = append(os.Environ(), "GH_TOKEN=", "GITHUB_TOKEN=")
	b, err := cmd.Output()
	token := strings.TrimSpace(string(b))
	if err != nil || token == "" {
		return "", errors.New("sign in with gh auth login or set GHC_PROXY_GO_UPDATE_TOKEN with repository read access")
	}
	return token, nil
}

type client struct {
	http  *http.Client
	token string
}

func (c client) get(ctx context.Context, path, accept string, limit int64) ([]byte, error) {
	hc := *c.http
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Only release assets may redirect. Signed download links do not need credentials.
		req.Header.Del("Authorization")
		if accept != "application/octet-stream" || len(via) > 3 || req.URL.Scheme != "https" || req.URL.User != nil ||
			!strings.HasSuffix(req.URL.Host, ".githubusercontent.com") {
			return http.ErrUseLastResponse
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+path, nil)
	if err != nil {
		return nil, errors.New("invalid release URL")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "ghc-proxy-go-updater")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, errors.New("cannot reach GitHub Releases, check the proxy and network")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 {
			return nil, fmt.Errorf("GitHub returned HTTP %d. Check repository access and that a release is published", resp.StatusCode)
		}
		return nil, fmt.Errorf("release download returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("invalid or incomplete GitHub download")
	}
	return data, nil
}

func (c client) fetch(ctx context.Context, current string) (string, []byte, error) {
	raw, err := c.get(ctx, "latest", "application/vnd.github+json", 2<<20)
	if err != nil {
		return "", nil, err
	}
	var r release
	if json.Unmarshal(raw, &r) != nil {
		return "", nil, errors.New("invalid GitHub release metadata")
	}
	newer, err := r.newer(current)
	if err != nil || !newer {
		return current, nil, err
	}
	a, err := r.archive()
	if err != nil {
		return "", nil, err
	}
	data, err := c.get(ctx, "assets/"+strconv.FormatInt(a.ID, 10), "application/octet-stream", a.Size)
	if err != nil {
		return "", nil, err
	}
	if int64(len(data)) != a.Size || fmt.Sprintf("sha256:%x", sha256.Sum256(data)) != a.Digest {
		return "", nil, errors.New("release archive failed SHA-256 verification")
	}
	return r.Tag, data, nil
}
