package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

const defaultServerFile = "server.json"

// PublisherVersion is set once by the CLI from the build version.
var PublisherVersion = "dev"

var releaseVersion = regexp.MustCompile(`^v?([0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6})$`)

func publisherUserAgent(version string) string {
	// Never include local build metadata, commit hashes or machine details.
	if match := releaseVersion.FindStringSubmatch(version); match != nil {
		return "mcp-publisher/" + match[1]
	}
	return "mcp-publisher/dev"
}

func PublishCommand(args []string) error {
	return PublishCommandContext(context.Background(), args)
}

func PublishCommandContext(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("publish", flag.ContinueOnError)
	skip := flags.Bool("skip-existing", false, "accept an identical active version")
	timeout := flags.Duration("retry-timeout", 4*time.Minute, "maximum time for package propagation retries (0 disables retries)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 || *timeout < 0 {
		return fmt.Errorf("usage: mcp-publisher publish [--skip-existing] [--retry-timeout duration] [server.json]")
	}
	serverFile := defaultServerFile
	if flags.NArg() == 1 {
		serverFile = flags.Arg(0)
	}
	return publishFile(ctx, serverFile, *skip, *timeout)
}

func readSubmission(serverFile string) ([]byte, apiv0.ServerJSON, error) {
	var serverJSON apiv0.ServerJSON
	serverData, err := os.ReadFile(serverFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, serverJSON, fmt.Errorf("server.json not found. Run 'mcp-publisher init' to create one")
		}
		return nil, serverJSON, fmt.Errorf("failed to read server.json: %w", err)
	}
	serverData = stripUTF8BOM(serverData)
	if err := validateJSONUnicode(serverFile, serverData); err != nil {
		return nil, serverJSON, err
	}

	if err := json.Unmarshal(serverData, &serverJSON); err != nil {
		return nil, serverJSON, fmt.Errorf("invalid server.json: %w", err)
	}

	return serverData, serverJSON, nil
}

// Warn once per invocation without reading credentials or changing the submission.
func warnLegacyTokens(serverFile string) {
	dirs := []string{"."}
	if dir := filepath.Dir(serverFile); dir != "." {
		dirs = append(dirs, dir)
	}
	for _, dir := range dirs {
		for _, name := range legacyIntermediateFiles {
			if info, err := os.Lstat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
				_, _ = fmt.Fprintf(os.Stderr, "warning: legacy token file %s found. Remove it before packaging and revoke any exposed credentials.\n", name)
				return
			}
		}
	}
}

func publishFile(ctx context.Context, serverFile string, skip bool, timeout time.Duration) error {
	serverData, serverJSON, err := readSubmission(serverFile)
	if err != nil {
		return err
	}

	warnLegacyTokens(serverFile)

	// Load saved token
	tokenPath, err := tokenFilePath()
	if err != nil {
		return err
	}

	tokenData, err := os.ReadFile(tokenPath)
	if err != nil {
		if os.IsNotExist(err) {
			return notAuthenticatedError()
		}
		return fmt.Errorf("failed to read token: %w", err)
	}

	var tokenInfo map[string]string
	if err := json.Unmarshal(tokenData, &tokenInfo); err != nil {
		return fmt.Errorf("invalid token data: %w", err)
	}

	registryURL := tokenInfo["registry"]
	if registryURL == "" {
		registryURL = DefaultRegistryURL
	}

	return publish(ctx, registryURL, tokenInfo, serverData, serverJSON, skip, timeout)
}

func publish(ctx context.Context, registryURL string, tokenInfo map[string]string, serverData []byte, serverJSON apiv0.ServerJSON, skip bool, timeout time.Duration) error {
	payload, err := json.Marshal(serverJSON)
	if err != nil {
		return fmt.Errorf("encoding submission: %w", err)
	}
	_, _ = fmt.Fprintf(os.Stdout, "Publishing %s@%s to %s...\n", singleLine(serverJSON.Name), singleLine(serverJSON.Version), singleLine(registryURL))
	start := time.Now()
	deadline := start.Add(timeout)
	var last *publishError
	for attempt := 0; ; attempt++ {
		token, err := publishToken(ctx, tokenInfo, registryURL)
		if err != nil {
			return err
		}
		if attempt > 0 && !time.Now().Before(deadline) {
			return missingVersionError(last, serverJSON, time.Since(start))
		}
		response, statusCode, err := publishToRegistry(ctx, registryURL, payload, token)
		if err == nil {
			_, _ = fmt.Fprintln(os.Stdout, "✓ Successfully published")
			_, _ = fmt.Fprintf(os.Stdout, "✓ Server %s version %s\n", singleLine(response.Server.Name), singleLine(response.Server.Version))

			return nil
		}
		var problem *publishError
		if statusCode != http.StatusBadRequest || !errors.As(err, &problem) {
			return describeRejection(ctx, registryURL, serverData, &serverJSON, statusCode, err)
		}
		if problem.Code == apiv0.VersionAlreadyExists {
			if !skip {
				return fmt.Errorf("publish failed: %w. For an identical active version, rerun with --skip-existing. For changed content, publish a new version", err)
			}
			return checkExisting(ctx, registryURL, serverJSON, serverData)
		}
		delay := retryDelay(problem.PublishFailure, attempt)
		if delay == 0 || time.Until(deadline) <= delay {
			if problem.Code == apiv0.PackageVersionNotFound {
				return missingVersionError(problem, serverJSON, time.Since(start))
			}
			return fmt.Errorf("publish failed: %w%s", err, npmPublishHints(problem, serverJSON))
		}
		last = problem
		_, _ = fmt.Fprintf(os.Stdout, "Package version unavailable. Retrying in %s (retry %d).\n", delay, attempt+1)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func publishToRegistry(ctx context.Context, registryURL string, jsonData []byte, token string) (*apiv0.ServerResponse, int, error) {
	// Ensure URL ends with the publish endpoint
	if !strings.HasSuffix(registryURL, "/") {
		registryURL += "/"
	}
	publishURL := registryURL + "v0/publish"

	// Create and send request
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, publishURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, 0, fmt.Errorf("error creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", publisherUserAgent(PublisherVersion))

	client := publishClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("error sending request: %w", err)
	}
	defer resp.Body.Close()

	// Read response
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("error reading response: %w", err)
	}

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		var rejection publishError
		if err := json.Unmarshal(body, &rejection); err != nil {
			return nil, resp.StatusCode, fmt.Errorf("server returned status %d: %s", resp.StatusCode, singleLine(string(body)))
		}
		rejection.status = resp.StatusCode
		if rejection.Detail == "" && len(rejection.Issues) == 0 && len(rejection.Errors) == 0 {
			rejection.Detail = string(body)
		}
		return nil, resp.StatusCode, &rejection
	}

	var serverResponse struct {
		apiv0.ServerResponse
		Validation *validators.ValidationResult `json:"validation"`
	}
	if err := json.Unmarshal(body, &serverResponse); err != nil {
		return nil, resp.StatusCode, err
	}

	if report := serverResponse.Validation; report != nil && len(report.Issues) > 0 {
		printValidationIssues(report, &serverResponse.Server)
	}
	return &serverResponse.ServerResponse, resp.StatusCode, nil
}

type publishError struct {
	apiv0.PublishFailure
	status int
	Detail string                       `json:"detail"`
	Issues []validators.ValidationIssue `json:"issues"`
	Errors []struct {
		Location string `json:"location"`
		Message  string `json:"message"`
	} `json:"errors"`
}

// Avoid interpreting server-provided control characters in terminals or CI.
func singleLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func (p *publishError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "server returned status %d: %s", p.status, singleLine(p.Detail))
	for _, issue := range p.Issues {
		fmt.Fprintf(&b, "\n  %s: %s", singleLine(issue.Path), singleLine(issue.Message))
	}
	for _, item := range p.Errors {
		fmt.Fprintf(&b, "\n  %s %s", singleLine(item.Location), singleLine(item.Message))
	}
	return b.String()
}

func describeRejection(ctx context.Context, registry string, data []byte, server *apiv0.ServerJSON, status int, err error) error {
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("publish failed: registry rejected the token. Run 'mcp-publisher login' again immediately before publishing")
	case http.StatusForbidden:
		var rejection *publishError
		if errors.As(err, &rejection) && rejection.Code == apiv0.VersionHeld {
			return fmt.Errorf("publish failed: %w", err)
		}
		return fmt.Errorf("publish failed: check your publication permissions for %s. %w", singleLine(server.Name), err)
	case http.StatusUnprocessableEntity:
		var problem *publishError
		if errors.As(err, &problem) && (len(problem.Issues) > 0 || len(problem.Errors) > 0) {
			return fmt.Errorf("validation failed: %w", err)
		}
		// Old registries only sent a summary. Fetch details for those responses.
		result, validateErr := validateViaAPI(ctx, registry, data)
		if validateErr == nil && !result.Valid {
			msg := printValidationIssues(result, server)
			if msg != "" {
				return errors.New(msg)
			}
			return errors.New("validation failed")
		}
	}
	return fmt.Errorf("publish failed: %w", err)
}
