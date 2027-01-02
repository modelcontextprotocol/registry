package v0

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

type packageReference struct {
	RegistryType    string `json:"registryType" enum:"npm,pypi"`
	Identifier      string `json:"identifier" minLength:"1"`
	Version         string `json:"version" doc:"Exact package version, including an empty string for an unpinned reference."`
	RegistryBaseURL string `json:"registryBaseUrl,omitempty"`
}

type removalPreview struct {
	Revision  string           `json:"revision"`
	Remaining apiv0.ServerJSON `json:"remaining"`
}

func planRemoval(current *apiv0.ServerResponse, ref packageReference) (*removalPreview, error) {
	data, err := json.Marshal(struct {
		Listing *apiv0.ServerResponse
		Package packageReference
	}{current, ref})
	if err != nil {
		return nil, huma.Error500InternalServerError("Could not calculate edit revision")
	}
	digest := sha256.Sum256(data)
	updated := current.Server
	updated.Packages = slices.DeleteFunc(slices.Clone(updated.Packages), func(p model.Package) bool {
		return ref == (packageReference{p.RegistryType, p.Identifier, p.Version, p.RegistryBaseURL})
	})
	switch len(current.Server.Packages) - len(updated.Packages) {
	case 0:
		return nil, huma.Error409Conflict("The exact package reference is absent")
	case 1:
		return &removalPreview{hex.EncodeToString(digest[:]), updated}, nil
	default:
		return nil, huma.Error409Conflict("Multiple package configurations match this reference. Use the full version edit to select one.")
	}
}

func RegisterPackageRemoval(api huma.API, prefix string, mgr *auth.JWTManager, registry service.RegistryService, cfg *config.Config) {
	type removalInput struct {
		PublisherMessage string `header:"X-Publisher-Message" maxLength:"500" doc:"Optional explanation visible to the publisher. Keep private audit evidence out of this field."`
		Authorization    string `header:"Authorization" required:"true"`
		Body             struct {
			Server   string           `json:"server" minLength:"1"`
			Version  string           `json:"version" minLength:"1"`
			Package  packageReference `json:"package"`
			Revision string           `json:"revision,omitempty" pattern:"^[0-9a-f]{64}$" doc:"Omit to preview. Supply the returned revision to apply."`
			Reason   string           `json:"reason,omitempty" maxLength:"500"`
		}
	}
	huma.Register(api, adminOperation(prefix, http.MethodPost, "package-removal", "remove-package-reference", "Preview or apply removal of one exact package reference"), func(ctx context.Context, in *removalInput) (*adminResponse[removalPreview], error) {
		claims, err := authorizeModerator(ctx, mgr, in.Authorization)
		if err != nil {
			return nil, err
		}
		current, err := registry.GetServerByNameAndVersion(ctx, in.Body.Server, in.Body.Version, false)
		if errors.Is(err, database.ErrNotFound) {
			return nil, huma.Error404NotFound("Listing version not found")
		}
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not read the listing")
		}
		plan, err := planRemoval(current, in.Body.Package)
		if err != nil {
			return nil, err
		}
		if in.Body.Revision != "" && in.Body.Revision != plan.Revision {
			return nil, huma.Error409Conflict("Listing or reference changed. Preview the removal again.")
		}
		if result := validators.ValidateSubmission(&plan.Remaining, validators.ValidationSchemaVersionAndSemantic.WithConfig(cfg)); !result.Valid {
			return nil, huma.Error422UnprocessableEntity("Remaining listing fails submission validation")
		}
		if in.Body.Revision == "" {
			return privateResponse(*plan), nil
		}
		if strings.TrimSpace(in.Body.Reason) == "" {
			return nil, huma.Error422UnprocessableEntity("A reason is required to apply removal")
		}
		detail, err := json.Marshal(in.Body.Package)
		if err != nil {
			return nil, huma.Error500InternalServerError("Could not record package reference")
		}
		ctx = listingModerationContext(ctx, claims, "remove-package", in.Body.Reason, detail, in.PublisherMessage)
		if _, err := registry.UpdateServer(ctx, current, &plan.Remaining, nil); err != nil {
			if errors.Is(err, service.ErrEditConflict) || errors.Is(err, database.ErrNotFound) {
				return nil, huma.Error409Conflict("Listing changed during edit. Preview the removal again.")
			}
			return nil, huma.Error400BadRequest("Could not apply package removal", err)
		}
		return privateResponse(*plan), nil
	})
}
