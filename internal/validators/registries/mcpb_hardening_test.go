package registries_test

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/registry/internal/validators/registries"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/assert"
)

func buildTestURL(host, path, rawQuery, fragment string, user *url.Userinfo) string {
	return (&url.URL{
		Scheme:   "https",
		User:     user,
		Host:     host,
		Path:     path,
		RawQuery: rawQuery,
		Fragment: fragment,
	}).String()
}

func buildRawTestURL(host, rawPath string) string {
	return "https://" + host + rawPath
}

func TestValidateMCPB_URLHardening(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	sha := strings.Repeat("a", 64)
	dot := "."
	dotDot := strings.Repeat(".", 2)
	encDot := fmt.Sprintf("%%%02x", '.')
	encDotDot := strings.Repeat(encDot, 2)
	encDotDotUpper := strings.Repeat(fmt.Sprintf("%%%02X", '.'), 2)

	rejected := []struct {
		name         string
		identifier   string
		errorMessage string
	}{
		{
			name:         "GitHub dot-dot in repo segment",
			identifier:   buildTestURL("github.com", "/owner/"+dotDot+"/releases/download/v1.0.0/mcp-server.mcpb", "", "", nil),
			errorMessage: "dot segment",
		},
		{
			name:         "GitHub dot-dot in tag segment",
			identifier:   buildTestURL("github.com", "/owner/repo/releases/download/"+dotDot+"/mcp-server.mcpb", "", "", nil),
			errorMessage: "dot segment",
		},
		{
			name:         "GitHub dot-dot in filename segment",
			identifier:   buildTestURL("github.com", "/owner/mcp-repo/releases/download/v1.0.0/"+dotDot, "", "", nil),
			errorMessage: "dot segment",
		},
		{
			name:         "GitHub single-dot segment",
			identifier:   buildTestURL("github.com", "/owner/mcp-repo/releases/download/"+dot+"/server.mcpb", "", "", nil),
			errorMessage: "dot segment",
		},
		{
			name:         "GitLab dot-dot in group path",
			identifier:   buildTestURL("gitlab.com", "/group/"+dotDot+"/repo/-/releases/v1.0.0/downloads/mcp-server.mcpb", "", "", nil),
			errorMessage: "dot segment",
		},
		{
			name:         "GitLab dot-dot in release tag",
			identifier:   buildTestURL("gitlab.com", "/group/repo/-/releases/"+dotDot+"/downloads/mcp-server.mcpb", "", "", nil),
			errorMessage: "dot segment",
		},
		{
			name:         "GitHub percent-encoded dot-dot in tag segment",
			identifier:   buildRawTestURL("github.com", "/owner/repo/releases/download/"+encDotDot+"/mcp-server.mcpb"),
			errorMessage: "dot segment",
		},
		{
			name:         "GitHub percent-encoded single-dot segment",
			identifier:   buildRawTestURL("github.com", "/owner/mcp-repo/releases/download/"+encDot+"/server.mcpb"),
			errorMessage: "dot segment",
		},
		{
			name:         "GitHub uppercase percent-encoded dot-dot segment",
			identifier:   buildRawTestURL("github.com", "/owner/repo/releases/download/"+encDotDotUpper+"/mcp-server.mcpb"),
			errorMessage: "dot segment",
		},
		{
			name:         "GitLab percent-encoded dot-dot in group path",
			identifier:   buildRawTestURL("gitlab.com", "/group/"+encDotDot+"/repo/-/releases/v1.0.0/downloads/mcp-server.mcpb"),
			errorMessage: "dot segment",
		},
		{
			name:         "embedded userinfo in URL",
			identifier:   buildTestURL("github.com", "/owner/repo/releases/download/v1.0.0/mcp-server.mcpb", "", "", url.User("alice")),
			errorMessage: "userinfo",
		},
		{
			name:         "mcp only in query string",
			identifier:   buildTestURL("github.com", "/owner/repo/releases/download/v1.0.0/server.tar.gz", "mcp=1", "", nil),
			errorMessage: "URL must contain 'mcp'",
		},
		{
			name:         "mcp only in fragment",
			identifier:   buildTestURL("github.com", "/owner/repo/releases/download/v1.0.0/server.tar.gz", "", "mcp", nil),
			errorMessage: "URL must contain 'mcp'",
		},
	}

	for _, tt := range rejected {
		t.Run(tt.name, func(t *testing.T) {
			pkg := model.Package{
				RegistryType: model.RegistryTypeMCPB,
				Identifier:   tt.identifier,
				FileSHA256:   sha,
			}
			err := registries.ValidateMCPB(ctx, pkg, "com.example/test")
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tt.errorMessage)
		})
	}

	validURLs := []string{
		buildTestURL("github.com", "/domdomegg/airtable-mcp-server/releases/download/v1.7.2/airtable-mcp-server.mcpb", "", "", nil),
		buildTestURL("github.com", "/owner/my.mcp.repo/releases/download/v1.0.0-rc.1/my.mcp.bundle.tar.gz", "", "", nil),
		buildTestURL("gitlab.com", "/group/subgroup/mcp-server/-/releases/v1.2.3/downloads/server.v1.mcpb", "", "", nil),
		buildTestURL("gitlab.com", "/group/mcp-server/-/package_files/12345/download", "", "", nil),
	}

	for _, u := range validURLs {
		t.Run("valid_"+u, func(t *testing.T) {
			assert.NoError(t, registries.ValidateMCPBURL(u))
		})
	}
}
