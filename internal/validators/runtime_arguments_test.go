package validators_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/validators"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func TestRuntimeArgumentPlacement(t *testing.T) {
	pos := func(value string) model.Argument {
		return model.Argument{Type: model.ArgumentTypePositional, InputWithVariables: model.InputWithVariables{Input: model.Input{Value: value}}}
	}
	named := func(name, value string) model.Argument {
		return model.Argument{Type: model.ArgumentTypeNamed, Name: name, InputWithVariables: model.InputWithVariables{Input: model.Input{Value: value}}}
	}
	input := model.Argument{Type: model.ArgumentTypePositional, ValueHint: "command"}
	prompt := named("--python", "")
	prompt.Description = "Choose Python"
	required := named("--registry", "")
	required.IsRequired = true
	choice := named("--python", "")
	choice.Choices = []string{"3.11", "3.12"}
	switchDefault := named("--offline", "")
	switchDefault.Default = "serve"
	requiredSwitch := named("-y", "")
	requiredSwitch.IsRequired = true
	typedSwitch := named("--yes", "true")
	typedSwitch.Format = model.FormatBoolean
	describedSwitch := named("-y", "")
	describedSwitch.Description = "Skip confirmation"
	for _, tc := range []struct {
		name, registry string
		args           []model.Argument
		wantIndex      int // -1 when no warning is expected
	}{
		{"subcommand", "npm", []model.Argument{pos("serve")}, 0},
		{"only first free argument", "npm", []model.Argument{named("-y", ""), pos("mcp"), pos("start")}, 1},
		{"bare named argument", "pypi", []model.Argument{named("serve", "")}, 0},
		{"prompt", "pypi", []model.Argument{input}, 0},
		{"template", "npm", []model.Argument{pos("{command}")}, 0},
		{"module invocation", "pypi", []model.Argument{pos("-m"), pos("example")}, 1},
		{"end of options", "npm", []model.Argument{pos("--"), pos("serve")}, 1},
		{"switch", "npm", []model.Argument{pos("-y")}, -1},
		{"split option", "npm", []model.Argument{pos("--registry"), pos("https://registry.npmjs.org")}, -1},
		{"npm config value", "npm", []model.Argument{pos("--location"), pos("user")}, -1},
		{"npm uppercase P is a switch", "npm", []model.Argument{pos("-P"), pos("serve")}, 1},
		{"npm retry count", "npm", []model.Argument{pos("--fetch-retries"), pos("2")}, -1},
		{"npm retry count then command", "npm", []model.Argument{pos("--fetch-retries"), pos("2"), pos("serve")}, 2},
		{"npm named retry count", "npm", []model.Argument{named("--fetch-retries", "2")}, -1},
		{"npm inline retry count", "npm", []model.Argument{pos("--fetch-retries=2"), pos("serve")}, 1},
		{"uv refresh target", "pypi", []model.Argument{pos("--refresh-package"), pos("example")}, -1},
		{"uv refresh target then command", "pypi", []model.Argument{named("--refresh-package", ""), pos("example"), pos("serve")}, 2},
		{"uv named refresh target", "pypi", []model.Argument{named("--refresh-package", "example")}, -1},
		{"uv upgrade shorthand", "pypi", []model.Argument{pos("-P"), pos("example")}, -1},
		{"uv config shorthand", "pypi", []model.Argument{pos("-C"), pos("key=value")}, -1},
		{"prompt then command", "pypi", []model.Argument{prompt, pos("serve")}, 1},
		{"required input then command", "npm", []model.Argument{required, pos("serve")}, 1},
		{"choices then input", "pypi", []model.Argument{choice, input}, 1},
		{"prompt alone", "pypi", []model.Argument{prompt}, -1},
		{"npm switch with separate value", "npm", []model.Argument{named("-y", "serve")}, 0},
		{"uv switch with separate value", "pypi", []model.Argument{named("--isolated", "example-server-secret")}, 0},
		{"required switch without value", "npm", []model.Argument{requiredSwitch}, -1},
		{"required switch then command", "npm", []model.Argument{requiredSwitch, pos("serve")}, 1},
		{"switch with default", "pypi", []model.Argument{switchDefault}, 0},
		{"boolean may expand to separate token", "npm", []model.Argument{typedSwitch}, 0},
		{"inline boolean", "npm", []model.Argument{pos("--yes=true")}, -1},
		{"switch description alone", "npm", []model.Argument{describedSwitch}, -1},
		{"unknown named option", "npm", []model.Argument{named("--custom-option", "value")}, -1},
		{"split input", "pypi", []model.Argument{named("--python", ""), input}, -1},
		{"split then free", "pypi", []model.Argument{pos("-p"), pos("3.12"), pos("serve")}, 2},
		{"inline then free", "pypi", []model.Argument{pos("--python=3.12"), pos("serve")}, 1},
		{"attached then free", "pypi", []model.Argument{named("--with", "example"), pos("serve")}, 1},
		{"explicit npm package", "npm", []model.Argument{named("--package", "example"), pos("tool")}, -1},
		{"explicit npm shorthand", "npm", []model.Argument{pos("-p"), pos("example"), pos("tool")}, -1},
		{"explicit uv distribution", "pypi", []model.Argument{pos("--from=example"), pos("tool")}, -1},
		{"late selector", "npm", []model.Argument{pos("serve"), named("--package", "example")}, 0},
		{"other runtime", "oci", []model.Argument{pos("run")}, -1},
		{"package arguments only", "pypi", nil, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := serverWithNPMPackage()
			pkg := server.Packages[0]
			pkg.RegistryType = tc.registry
			pkg.RuntimeArguments = tc.args
			pkg.PackageArguments = []model.Argument{pos("start")}
			server.Packages = append(server.Packages, pkg)

			result := validators.ValidateSubmission(&server, validators.ValidationSemanticOnly)
			require.True(t, result.Valid, result.Issues)
			if tc.wantIndex < 0 {
				require.Empty(t, result.Issues)
				return
			}
			require.Len(t, result.Issues, 1)
			issue := result.Issues[0]
			require.Equal(t, validators.ValidationIssueTypeLinter, issue.Type)
			require.Equal(t, validators.ValidationIssueSeverityWarning, issue.Severity)
			require.Equal(t, "misplaced-runtime-argument", issue.Reference)
			require.Equal(t, fmt.Sprintf("packages[1].runtimeArguments[%d]", tc.wantIndex), issue.Path)
			require.Contains(t, issue.Message, "packageArguments")
			require.NotContains(t, issue.Message, "example-server-secret")
		})
	}
}
