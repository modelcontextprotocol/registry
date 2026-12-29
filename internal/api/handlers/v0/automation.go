package v0

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
)

func automationError(err error) error {
	switch {
	case errors.Is(err, database.ErrFindingChanged):
		return huma.Error409Conflict("Policy, action, finding or listing changed. Refresh before retrying.")
	case errors.Is(err, database.ErrInvalidInput):
		return huma.Error422UnprocessableEntity("A valid rule and nonblank reason are required.")
	default:
		return huma.Error503ServiceUnavailable("Could not complete the moderation operation.")
	}
}

func registerAutomation(api huma.API, prefix string, mgr *auth.JWTManager, store database.AutomationStore) {
	type policyInput struct {
		Authorization string `header:"Authorization" required:"true"`
	}
	huma.Register(api, adminOperation(prefix, http.MethodGet, "automation-policy", "get-automation-policy", "Read runtime moderation switches"), func(ctx context.Context, in *policyInput) (*adminResponse[database.AutomationPolicy], error) {
		if _, err := authorizeModerator(ctx, mgr, in.Authorization); err != nil {
			return nil, err
		}
		p, err := store.AutomationPolicy(ctx)
		if err != nil {
			return nil, automationError(err)
		}
		return privateResponse(p), nil
	})
	type ruleInput struct {
		Authorization string `header:"Authorization" required:"true"`
		Body          struct {
			Revision int64  `json:"revision" minimum:"1"`
			Rule     string `json:"rule" enum:"pause,malware,broken,remove,dismiss,publish,image-hold,image-remove"`
			Enabled  bool   `json:"enabled"`
			Reason   string `json:"reason" minLength:"1" maxLength:"500"`
		}
	}
	huma.Register(api, adminOperation(prefix, http.MethodPost, "automation-policy", "set-automation-policy", "Change one moderation switch at the reviewed revision"), func(ctx context.Context, in *ruleInput) (*adminResponse[database.AutomationPolicy], error) {
		claims, err := authorizeModerator(ctx, mgr, in.Authorization)
		if err != nil {
			return nil, err
		}
		b := in.Body
		p, err := store.SetAutomationRule(ctx, b.Revision, b.Rule, b.Enabled, moderatorIdentity(claims), b.Reason)
		if err != nil {
			return nil, automationError(err)
		}
		return privateResponse(p), nil
	})
	type runsInput struct {
		Authorization string `header:"Authorization" required:"true"`
		Before        int64  `query:"before" minimum:"1"`
		Limit         int    `query:"limit" minimum:"1" maximum:"30" default:"7"`
	}
	huma.Register(api, adminOperation(prefix, http.MethodGet, "automation-runs", "automation-runs", "Read signed decisions and applied action IDs"), func(ctx context.Context, in *runsInput) (*adminResponse[[]database.SweepPreview], error) {
		if _, err := authorizeModerator(ctx, mgr, in.Authorization); err != nil {
			return nil, err
		}
		runs, err := store.AutomationRuns(ctx, in.Before, in.Limit)
		if err != nil {
			return nil, automationError(err)
		}
		return privateResponse(runs), nil
	})
	type undoInput struct {
		Authorization string `header:"Authorization" required:"true"`
		Body          struct {
			ActionID int64  `json:"actionId" minimum:"1"`
			Reason   string `json:"reason" minLength:"1" maxLength:"500"`
		}
	}
	huma.Register(api, adminOperation(prefix, http.MethodPost, "automation-undo", "undo-automation", "Reverse one unchanged action and reopen the finding for manual review"), func(ctx context.Context, in *undoInput) (*struct{}, error) {
		claims, err := authorizeModerator(ctx, mgr, in.Authorization)
		if err != nil {
			return nil, err
		}
		if err = store.UndoAutomation(ctx, in.Body.ActionID, moderatorIdentity(claims), in.Body.Reason, service.LatestVersion); err != nil {
			return nil, automationError(err)
		}
		return &struct{}{}, nil
	})
}
