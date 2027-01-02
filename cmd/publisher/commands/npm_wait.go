package commands

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"golang.org/x/mod/semver"
)

// Only exact, shell-safe public package names and versions may appear in a lookup or copyable hint.
var npmName = regexp.MustCompile(`^(@[a-zA-Z0-9][a-zA-Z0-9._~-]*/)?[a-zA-Z0-9][a-zA-Z0-9._~-]*$`)

type npmRelease struct{ name, version string }

func npmReleases(server apiv0.ServerJSON) ([]npmRelease, error) {
	var releases []npmRelease
	seen := make(map[npmRelease]bool)
	for i, p := range server.Packages {
		if p.RegistryType != model.RegistryTypeNPM {
			continue
		}
		if p.RegistryBaseURL != "" && p.RegistryBaseURL != model.RegistryURLNPM {
			return nil, fmt.Errorf("packages[%d] must use the public npm registry", i)
		}
		v := "v" + p.Version
		if !npmName.MatchString(p.Identifier) || !semver.IsValid(v) || semver.Canonical(v)+semver.Build(v) != v {
			return nil, fmt.Errorf("packages[%d] requires an npm name and exact version", i)
		}
		r := npmRelease{p.Identifier, p.Version}
		if !seen[r] {
			releases = append(releases, r)
			seen[r] = true
		}
	}
	return releases, nil
}

func (r npmRelease) hint() string {
	return fmt.Sprintf("npm view --registry=%s --prefer-online -- '%s@%s' version", model.RegistryURLNPM, r.name, r.version)
}

func missingVersionError(problem *publishError, server apiv0.ServerJSON, elapsed time.Duration) error {
	return fmt.Errorf("publish failed after %s: %w%s", elapsed.Round(time.Millisecond), problem, npmPublishHints(problem, server))
}

func npmPublishHints(problem *publishError, server apiv0.ServerJSON) string {
	if problem.RegistryType != model.RegistryTypeNPM ||
		(problem.Code != apiv0.PackageInvalid && problem.Code != apiv0.PackageVersionNotFound) {
		return ""
	}
	releases, err := npmReleases(server)
	if err != nil || len(releases) == 0 {
		return ""
	}
	var hints strings.Builder
	hints.WriteString("\nCheck the npm package name and version. For a new release, run 'mcp-publisher wait-for-npm' with the same file before logging in again.")
	// A rejection identifies the registry, not the package index. List all candidates.
	for _, r := range releases {
		fmt.Fprintf(&hints, "\n  %s", r.hint())
	}
	return hints.String()
}

// WaitForNPM checks public metadata before login. No token or registry configuration is read.
func WaitForNPM(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("wait-for-npm", flag.ContinueOnError)
	timeout := flags.Duration("timeout", 10*time.Minute, "total wait for public npm versions")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 || *timeout <= 0 {
		return fmt.Errorf("usage: mcp-publisher wait-for-npm [--timeout duration] [server.json]")
	}
	file := defaultServerFile
	if flags.NArg() == 1 {
		file = flags.Arg(0)
	}
	_, server, err := readSubmission(file)
	if err != nil {
		return err
	}
	releases, err := npmReleases(server)
	if err != nil {
		return err
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	client := publishClient() // Refuse redirects, including those to other hosts.
	client.Timeout = 10 * time.Second
	for _, r := range releases {
		_, _ = fmt.Fprintf(os.Stdout, "Checking %s@%s on npm...\n", r.name, r.version)
		for {
			ready, err := r.available(ctx, client)
			if err != nil {
				return fmt.Errorf("checking %s@%s after %s: %w\n  %s", r.name, r.version, time.Since(start).Round(time.Millisecond), err, r.hint())
			}
			if ready {
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s@%s unavailable after %s: %w\n  %s", r.name, r.version, time.Since(start).Round(time.Millisecond), ctx.Err(), r.hint())
			case <-time.After(15 * time.Second):
			}
		}
	}
	return nil
}

func (r npmRelease) available(ctx context.Context, client *http.Client) (bool, error) {
	endpoint := model.RegistryURLNPM + "/" + url.PathEscape(r.name) + "/" + url.PathEscape(r.version)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", publisherUserAgent(PublisherVersion))
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("npm returned HTTP %d", resp.StatusCode)
	}
	var meta struct{ Name, Version string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&meta); err != nil {
		return false, fmt.Errorf("invalid npm metadata: %w", err)
	}
	if meta.Name != r.name || meta.Version != r.version {
		return false, fmt.Errorf("npm returned a different package or version")
	}
	return true, nil
}
