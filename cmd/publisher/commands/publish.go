package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

func PublishCommand(args []string) error {
	// Check for server.json file
	serverFile := "server.json"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		serverFile = args[0]
	}

	// Read server.json
	serverData, err := os.ReadFile(serverFile)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("server.json not found. Run 'mcp-publisher init' to create one")
		}
		return fmt.Errorf("failed to read server.json: %w", err)
	}
	if err := validateJSONUnicode(serverFile, serverData); err != nil {
		return err
	}

	// Validate JSON
	var serverJSON apiv0.ServerJSON
	if err := json.Unmarshal(serverData, &serverJSON); err != nil {
		return fmt.Errorf("invalid server.json: %w", err)
	}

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

	token, err := publishToken(context.Background(), tokenInfo, registryURL)
	if err != nil {
		return err
	}

	// Publish to registry
	_, _ = fmt.Fprintf(os.Stdout, "Publishing %s@%s to %s...\n", serverJSON.Name, serverJSON.Version, registryURL)
	response, statusCode, err := publishToRegistry(registryURL, serverData, token)
	if err != nil {
		return describeRejection(registryURL, serverData, &serverJSON, statusCode, err)
	}

	_, _ = fmt.Fprintln(os.Stdout, "✓ Successfully published")
	_, _ = fmt.Fprintf(os.Stdout, "✓ Server %s version %s\n", response.Server.Name, response.Server.Version)

	return nil
}

func publishToRegistry(registryURL string, serverData []byte, token string) (*apiv0.ServerResponse, int, error) {
	if err := validateJSONUnicode("server.json", serverData); err != nil {
		return nil, 0, err
	}

	// Parse the server JSON data
	var serverJSON apiv0.ServerJSON
	err := json.Unmarshal(serverData, &serverJSON)
	if err != nil {
		return nil, 0, fmt.Errorf("error parsing server.json file: %w", err)
	}

	// Convert to JSON
	jsonData, err := json.Marshal(serverJSON)
	if err != nil {
		return nil, 0, fmt.Errorf("error serializing request: %w", err)
	}

	// Ensure URL ends with the publish endpoint
	if !strings.HasSuffix(registryURL, "/") {
		registryURL += "/"
	}
	publishURL := registryURL + "v0/publish"

	// Create and send request
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, publishURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, 0, fmt.Errorf("error creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("error sending request: %w", err)
	}
	defer resp.Body.Close()

	// Read response
	body, err := io.ReadAll(resp.Body)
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

	var serverResponse apiv0.ServerResponse
	if err := json.Unmarshal(body, &serverResponse); err != nil {
		return nil, resp.StatusCode, err
	}

	return &serverResponse, resp.StatusCode, nil
}

type publishError struct {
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

func describeRejection(registry string, data []byte, server *apiv0.ServerJSON, status int, err error) error {
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("publish failed: registry rejected the token. Run 'mcp-publisher login' again immediately before publishing")
	case http.StatusForbidden:
		return fmt.Errorf("publish failed: check your publication permissions for %s. %w", singleLine(server.Name), err)
	case http.StatusUnprocessableEntity:
		var problem *publishError
		if errors.As(err, &problem) && (len(problem.Issues) > 0 || len(problem.Errors) > 0) {
			return fmt.Errorf("validation failed: %w", err)
		}
		// Old registries only sent a summary. Fetch details for those responses.
		result, validateErr := validateViaAPI(registry, data)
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
