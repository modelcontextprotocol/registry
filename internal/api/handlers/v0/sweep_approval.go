package v0

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
)

type approvalInput struct {
	Authorization string `header:"Authorization" required:"true"`
	Body          struct {
		RunID      int64   `json:"runId" minimum:"1"`
		FindingIDs []int64 `json:"findingIds" minItems:"1" maxItems:"100" uniqueItems:"true"`
		Revision   string  `json:"revision,omitempty" pattern:"^[0-9]{10}[.][0-9a-f]{64}$"`
		Reason     string  `json:"reason,omitempty" maxLength:"500"`
	}
}

type approvalResult struct {
	PreviewOnly bool                    `json:"previewOnly"`
	Revision    string                  `json:"revision,omitempty"`
	ExpiresAt   *time.Time              `json:"expiresAt,omitempty"`
	Selection   *database.SweepApproval `json:"selection"`
}

func registerSweepApproval(api huma.API, prefix string, mgr *auth.JWTManager, store database.ModerationStore, registry service.RegistryService, cfg *config.Config) {
	op := adminOperation(prefix, http.MethodPost, "automation-approval", "approve-sweep-actions", "Preview selected verified findings or apply the reviewed revision once")
	huma.Register(api, op, func(ctx context.Context, in *approvalInput) (*adminResponse[approvalResult], error) {
		claims, err := authorizeModerator(ctx, mgr, in.Authorization)
		if err != nil {
			return nil, err
		}
		plan, err := store.LatestSweepPreview(ctx)
		if err != nil {
			return nil, automationError(err)
		}
		selection, err := plan.SelectApproval(in.Body.RunID, in.Body.FindingIDs)
		if err != nil {
			return nil, approvalError(err)
		}
		if cfg.SweepPaused || !reflect.DeepEqual(plan.Verification.Policy, sweepPolicy(cfg)) {
			return nil, approvalError(database.ErrApprovalBlocked)
		}
		request, result, err := prepareApproval(in, selection, moderatorIdentity(claims), cfg.SweepSigningKey)
		if err != nil {
			return nil, err
		}
		// Recheck upstream outside the transaction on both requests. Only use
		// signed evidence for hosted discovery. Never probe endpoints from the API.
		verifier, recheck := newSweepVerifier(store, registry, cfg, plan.Hosted)
		if !verifier.recheckApproval(ctx, selection) || recheck.MergeSafety(nil) != nil {
			return nil, huma.Error409Conflict("Could not reconfirm every selected action. Refresh the preview.")
		}
		if err = store.ReviewSweepActions(ctx, selection, request, service.LatestVersion); err != nil {
			return nil, approvalError(err)
		}
		return privateResponse(result), nil
	})
}

func approvalError(err error) error {
	switch {
	case errors.Is(err, database.ErrInvalidInput):
		return huma.Error422UnprocessableEntity("Select 1 to 100 distinct positive finding IDs from one run.")
	case errors.Is(err, database.ErrApprovalBlocked), errors.Is(err, database.ErrApprovalLimit), errors.Is(err, database.ErrApprovalIneligible):
		return huma.Error409Conflict(err.Error())
	default:
		return automationError(err)
	}
}

// Authenticate the precise preview, including its run, policy, evidence,
// revisions, moderator and expiration. A token alone never authorizes a write.
func approvalRevision(key, actor string, selection *database.SweepApproval, expiry int64) (string, error) {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte("registry-approval-v1\n"))
	data, err := json.Marshal(struct {
		Actor     string
		Expires   int64
		Selection *database.SweepApproval
	}{actor, expiry, selection})
	if err != nil {
		return "", err
	}
	mac.Write(data)
	return strconv.FormatInt(expiry, 10) + "." + hex.EncodeToString(mac.Sum(nil)), nil
}

func prepareApproval(in *approvalInput, selection *database.SweepApproval, actor, key string) (database.ApprovalRequest, approvalResult, error) {
	b := in.Body
	req := database.ApprovalRequest{Actor: actor, Reason: strings.TrimSpace(b.Reason), Apply: b.Revision != ""}
	result := approvalResult{PreviewOnly: !req.Apply, Selection: selection}
	if req.Apply != (req.Reason != "") || strings.ContainsRune(req.Reason, 0) {
		return req, result, huma.Error422UnprocessableEntity("Applying requires both a preview revision and a nonblank reason.")
	}
	expiry := time.Now().UTC().Add(10 * time.Minute)
	if selection.ValidUntil.Before(expiry) {
		expiry = selection.ValidUntil
	}
	if req.Apply {
		stamp, _, _ := strings.Cut(b.Revision, ".")
		unix, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil {
			return req, result, huma.Error422UnprocessableEntity("Invalid selection revision.")
		}
		expiry = time.Unix(unix, 0).UTC()
	}
	req.ExpiresAt = expiry.Truncate(time.Second)
	revision, err := approvalRevision(key, actor, selection, req.ExpiresAt.Unix())
	if err != nil {
		return req, result, automationError(err)
	}
	if !req.ExpiresAt.After(time.Now()) || req.Apply && !hmac.Equal([]byte(b.Revision), []byte(revision)) {
		return req, result, huma.Error409Conflict("Approval expired or selection changed. Preview the exact findings again.")
	}
	if !req.Apply {
		result.ExpiresAt = &req.ExpiresAt
		result.Revision = revision
	}
	return req, result, nil
}

func (v *sweepVerifier) recheckApproval(ctx context.Context, selection *database.SweepApproval) bool {
	bounded, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	for _, a := range selection.Actions {
		current := v.verify(bounded, a.Finding, selection.ObservedAt)
		current.Rule = a.Decision.Rule
		// JSON preserves the instant but can change the time zone identity.
		if saved := a.Decision.ListingUpdatedAt; saved != nil && current.ListingUpdatedAt != nil && current.ListingUpdatedAt.Equal(*saved) {
			current.ListingUpdatedAt = saved
		}
		if !reflect.DeepEqual(current, a.Decision) {
			return false
		}
	}
	return bounded.Err() == nil
}
