package v0

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/service"
)

func RegisterSweepPreview(api huma.API, prefix string, mgr *auth.JWTManager, store database.ModerationStore, registry service.RegistryService, cfg *config.Config) {
	key := cfg.SweepSigningKey
	type previewInput struct {
		Authorization string `header:"Authorization" required:"true"`
	}
	huma.Register(api, adminOperation(prefix, http.MethodGet, "sweep-preview", "sweep-preview", "Read the latest automatic moderation preview"), func(ctx context.Context, in *previewInput) (*adminResponse[*database.SweepPreview], error) {
		if _, err := authorizeModerator(ctx, mgr, in.Authorization); err != nil {
			return nil, err
		}
		plan, err := store.LatestSweepPreview(ctx)
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not read sweep preview")
		}
		if plan == nil {
			return nil, huma.Error404NotFound("No signed sweep has been received")
		}
		plan.CoverageUpdates, err = store.CoverageUpdates(ctx, plan)
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not reconcile coverage with moderation history")
		}
		if time.Since(plan.ObservedAt) > 36*time.Hour {
			plan.Paused = append(plan.Paused, "stale report")
		}
		if v := plan.Verification; v != nil && time.Since(v.ObservedAt) > 26*time.Hour {
			v.Paused = append(v.Paused, "late sweep")
			v.NeedsAttention = true
		}
		return privateResponse(plan), nil
	})
	if len(key) < 32 {
		return
	}
	registerSweepBudget(api, prefix, key, store)
	registerSweepCache(api, prefix, key, store)
	registerSweepApproval(api, prefix, mgr, store, registry, cfg)
	type submissionInput struct {
		Signature string `header:"X-Sweep-Signature" required:"true"`
		RawBody   []byte `contentType:"application/json"`
	}
	op := adminOperation(prefix, http.MethodPost, "sweep-reports", "submit-sweep-report", "Submit a signed sweep report")
	op.Security = nil
	op.Hidden = true
	op.SkipValidateBody = true
	op.MaxBodyBytes = 8 << 20
	huma.Register(api, op, func(ctx context.Context, in *submissionInput) (*struct{}, error) {
		if !hmac.Equal([]byte(in.Signature), []byte(malware.SignSubmission(key, in.RawBody))) {
			return nil, huma.Error401Unauthorized("Invalid sweep signature")
		}
		var s malware.Submission
		if err := json.Unmarshal(in.RawBody, &s); err != nil || !s.Valid(time.Now()) {
			return nil, huma.Error422UnprocessableEntity("Invalid or expired sweep report")
		}
		if err := store.RecordSweep(ctx, s); err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not record sweep report")
		}
		if err := verifySweep(ctx, store, registry, cfg, s.ObservedAt); err != nil {
			slog.WarnContext(ctx, "REGISTRY_MODERATION_EXCEPTION", "reason", "verification or commit failed")
			return nil, huma.Error503ServiceUnavailable("Could not verify sweep preview")
		}
		return &struct{}{}, nil
	})
}

func registerSweepCache(api huma.API, prefix, key string, store database.ModerationStore) {
	type input struct {
		Stamp     string `header:"X-Sweep-At" required:"true"`
		Signature string `header:"X-Sweep-Signature" required:"true"`
	}
	type output struct {
		CacheControl string `header:"Cache-Control"`
		Signature    string `header:"X-Sweep-Signature"`
		Body         *malware.ArtifactCache
	}
	op := adminOperation(prefix, http.MethodGet, "sweep-cache", "read-sweep-cache", "Read the rolling sweep cache")
	op.Security = nil
	op.Hidden = true
	huma.Register(api, op, func(ctx context.Context, in *input) (*output, error) {
		at, err := time.Parse(time.RFC3339Nano, in.Stamp)
		if err != nil || time.Since(at).Abs() > 5*time.Minute || !hmac.Equal([]byte(in.Signature), []byte(malware.CacheSignature(key, in.Stamp, nil))) {
			return nil, huma.Error401Unauthorized("Invalid sweep cache signature")
		}
		cache, err := store.SweepCache(ctx)
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not read sweep cache")
		}
		return &output{CacheControl: adminCacheControl, Signature: malware.CacheSignature(key, in.Stamp, cache), Body: cache}, nil
	})
}

func registerSweepBudget(api huma.API, prefix, key string, store database.ModerationStore) {
	type input struct {
		Signature string `header:"X-Sweep-Signature" required:"true"`
		RawBody   []byte `contentType:"application/json"`
	}
	type output struct {
		CacheControl string `header:"Cache-Control"`
		Signature    string `header:"X-Sweep-Signature"`
		Body         *malware.BudgetGrant
	}
	op := adminOperation(prefix, http.MethodPost, "sweep-budget", "coordinate-sweep-budget", "Reserve or release the shared provider budget")
	op.Security = nil
	op.Hidden = true
	op.SkipValidateBody = true
	op.MaxBodyBytes = 4096
	huma.Register(api, op, func(ctx context.Context, in *input) (*output, error) {
		if !hmac.Equal([]byte(in.Signature), []byte(malware.BudgetSignature(key, in.RawBody, nil))) {
			return nil, huma.Error401Unauthorized("Invalid budget signature")
		}
		var req malware.BudgetRequest
		if json.Unmarshal(in.RawBody, &req) != nil || !req.Valid(time.Now()) {
			return nil, huma.Error422UnprocessableEntity("Invalid or expired budget request")
		}
		grant, err := store.SweepBudget(ctx, req)
		if errors.Is(err, database.ErrSweepBusy) {
			return nil, huma.Error409Conflict("Sweep budget unavailable")
		}
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not coordinate sweep")
		}
		return &output{CacheControl: adminCacheControl, Signature: malware.BudgetSignature(key, in.RawBody, grant), Body: grant}, nil
	})
}
