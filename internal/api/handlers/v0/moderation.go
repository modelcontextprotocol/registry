package v0

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
)

func moderatorIdentity(c *auth.JWTClaims) string {
	return string(c.AuthMethod) + ":" + c.AuthMethodSubject
}

func moderationContext(ctx context.Context, c *auth.JWTClaims, action, reason string, detail json.RawMessage) context.Context {
	if !hasModerationAuthority(c.Permissions) {
		return ctx
	}
	return database.WithModeration(ctx, database.ModerationAction{Actor: moderatorIdentity(c), Action: action, Reason: reason, Detail: detail})
}

func adminOperation(prefix, method, path, id, summary string) huma.Operation {
	return huma.Operation{Method: method, Path: prefix + "/admin/" + path, OperationID: id + strings.ReplaceAll(prefix, "/", "-"), Summary: summary,
		Tags: []string{"admin"}, Security: []map[string][]string{{securitySchemeBearer: {}}}}
}

type historyPage struct {
	Entries           []database.ModerationEntry `json:"entries" nullable:"false"`
	VersionsTakenDown int64                      `json:"versionsTakenDown" doc:"Distinct versions placed on a hold since moderation history began, including versions subsequently restored."`
}

const adminCacheControl = "private, no-store"

type adminResponse[T any] struct {
	CacheControl string `header:"Cache-Control"`
	Body         T
}

func privateResponse[T any](body T) *adminResponse[T] {
	return &adminResponse[T]{CacheControl: adminCacheControl, Body: body}
}

// RegisterModerationEndpoints exposes the shared history and review queue to global editors.
func RegisterModerationEndpoints(api huma.API, prefix string, mgr *auth.JWTManager, store database.ModerationStore) {
	type historyInput struct {
		Authorization string `header:"Authorization" required:"true"`
		FindingID     int64  `query:"findingId" minimum:"0" doc:"Show previous decisions for this finding."`
		Before        int64  `query:"before" minimum:"0"`
		Limit         int    `query:"limit" minimum:"1" maximum:"200" default:"100"`
	}
	huma.Register(api, adminOperation(prefix, http.MethodGet, "moderation-history", "moderation-history", "Read moderation history"), func(ctx context.Context, in *historyInput) (*adminResponse[historyPage], error) {
		if _, err := authorizeModerator(ctx, mgr, in.Authorization); err != nil {
			return nil, err
		}
		rows, err := store.ModerationHistory(ctx, in.Before, in.FindingID, in.Limit)
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not read moderation history")
		}
		count, err := store.CountTakedowns(ctx)
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not count takedowns")
		}
		return privateResponse(historyPage{rows, count}), nil
	})
	registerSweepEndpoints(api, prefix, mgr, store)
	registerAutomation(api, prefix, mgr, store)
}

func registerSweepEndpoints(api huma.API, prefix string, mgr *auth.JWTManager, store database.ModerationStore) {
	type observeInput struct {
		Authorization string `header:"Authorization" required:"true"`
		Body          struct {
			FinalBatch bool              `json:"finalBatch,omitempty" doc:"Advance the import checkpoint once all findings from this report have been submitted."`
			ObservedAt time.Time         `json:"observedAt"`
			Findings   []malware.Finding `json:"findings" maxItems:"100"`
		}
	}
	huma.Register(api, adminOperation(prefix, http.MethodPost, "sweep-findings", "observe-sweep-findings", "Record findings from a sweep"), func(ctx context.Context, in *observeInput) (*struct{}, error) {
		if _, err := authorizeModerator(ctx, mgr, in.Authorization); err != nil {
			return nil, err
		}
		if in.Body.ObservedAt.IsZero() || in.Body.ObservedAt.After(time.Now().Add(time.Minute)) {
			return nil, huma.Error422UnprocessableEntity("Expected the sweep observation time")
		}
		for _, f := range in.Body.Findings {
			if f.Server == "" || f.Version == "" || f.Package == "" || f.RegistryType == "" {
				return nil, huma.Error422UnprocessableEntity("Finding must identify its listing and package")
			}
			switch f.Reason {
			case malware.ReasonMalware, malware.ReasonNoFiles, malware.ReasonMissingPackage, malware.ReasonUnchecked:
			default:
				return nil, huma.Error422UnprocessableEntity("Unknown sweep finding reason")
			}
		}
		if err := store.ObserveFindings(ctx, in.Body.ObservedAt, in.Body.Findings, in.Body.FinalBatch); err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not record sweep findings")
		}
		return &struct{}{}, nil
	})
	type listInput struct {
		Authorization string `header:"Authorization" required:"true"`
		After         int64  `query:"after" minimum:"0"`
		Limit         int    `query:"limit" minimum:"1" maximum:"200" default:"100"`
		All           bool   `query:"all" doc:"Include reviewed findings."`
	}
	type findingsPage struct {
		ImportedThrough *time.Time              `json:"importedThrough,omitempty"`
		Findings        []database.SweepFinding `json:"findings" nullable:"false"`
	}
	huma.Register(api, adminOperation(prefix, http.MethodGet, "sweep-findings", "list-sweep-findings", "List open sweep findings"), func(ctx context.Context, in *listInput) (*adminResponse[findingsPage], error) {
		if _, err := authorizeModerator(ctx, mgr, in.Authorization); err != nil {
			return nil, err
		}
		rows, err := store.ListFindings(ctx, in.After, in.Limit, in.All)
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not read sweep findings")
		}
		through, err := store.LastSweepImport(ctx)
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not read the sweep import checkpoint")
		}
		return privateResponse(findingsPage{Findings: rows, ImportedThrough: through}), nil
	})
	type reviewInput struct {
		Authorization string `header:"Authorization" required:"true"`
		ID            int64  `path:"id" minimum:"1"`
		Body          struct {
			Revision int64  `json:"revision" minimum:"1"`
			Outcome  string `json:"outcome" enum:"actioned,dismissed"`
			Reason   string `json:"reason" minLength:"1" maxLength:"500"`
		}
	}
	huma.Register(api, adminOperation(prefix, http.MethodPost, "sweep-findings/{id}/review", "review-sweep-finding", "Record a decision on the reviewed evidence"), func(ctx context.Context, in *reviewInput) (*struct{}, error) {
		c, err := authorizeModerator(ctx, mgr, in.Authorization)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Body.Reason) == "" {
			return nil, huma.Error422UnprocessableEntity("A review reason is required")
		}
		err = store.ReviewFinding(ctx, in.ID, in.Body.Revision, moderatorIdentity(c), in.Body.Outcome, in.Body.Reason)
		if errors.Is(err, database.ErrFindingChanged) {
			return nil, huma.Error409Conflict("Fetch the current open finding before reviewing")
		}
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not record decision")
		}
		return &struct{}{}, nil
	})
	registerSweepDismissal(api, prefix, mgr, store)
}

func registerSweepDismissal(api huma.API, prefix string, mgr *auth.JWTManager, store database.ModerationStore) {
	type input struct {
		Authorization string `header:"Authorization" required:"true"`
		ID            int64  `path:"id" minimum:"1"`
		Body          struct {
			Revision int64                      `json:"revision" minimum:"1"`
			Apply    *database.DismissalPreview `json:"apply,omitempty" doc:"The exact returned preview to recheck and dismiss."`
		}
	}
	huma.Register(api, adminOperation(prefix, http.MethodPost, "sweep-findings/{id}/dismissal", "sweep-dismissal", "Preview or apply a stale finding dismissal"), func(ctx context.Context, in *input) (*adminResponse[database.DismissalPreview], error) {
		c, err := authorizeModerator(ctx, mgr, in.Authorization)
		if err != nil {
			return nil, err
		}
		plan, err := store.SweepDismissal(ctx, in.ID, in.Body.Revision, moderatorIdentity(c), in.Body.Apply)
		if errors.Is(err, database.ErrFindingChanged) {
			return nil, huma.Error409Conflict("Finding or dismissal eligibility changed. Preview the open finding again.")
		}
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not check the sweep dismissal")
		}
		return privateResponse(*plan), nil
	})
}
