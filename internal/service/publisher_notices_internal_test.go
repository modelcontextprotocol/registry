package service

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/validators"
	"github.com/stretchr/testify/require"
)

type noticeStore struct {
	database.Database
	fail bool
}

func (s noticeStore) PublisherNotices(ctx context.Context, name string) ([]database.PublisherNotice, error) {
	if _, ok := ctx.Deadline(); !ok || s.fail {
		return nil, context.DeadlineExceeded
	}
	return []database.PublisherNotice{
		{Server: name, Version: "1.0", Reason: "repository-moved", Message: "Review repository.url."},
		{Server: "org.other/tool", Version: "2", Reason: "private", Message: "not for this publisher"},
	}, nil
}

func TestPublisherNoticesAreScopedAndAdvisory(t *testing.T) {
	r := &validators.ValidationResult{Valid: true}
	s := registryServiceImpl{db: noticeStore{fail: true}}
	s.previewPublisherNotices(t.Context(), "org.example/app", r)
	require.Empty(t, r.Issues)
	s.db = noticeStore{}
	s.previewPublisherNotices(t.Context(), "org.example/app", r)
	require.True(t, r.Valid)
	require.Len(t, r.Issues, 1)
	require.Equal(t, "sweep-repository-moved", r.Issues[0].Reference)
	require.Equal(t, validators.ValidationIssueSeverityWarning, r.Issues[0].Severity)
	require.Contains(t, r.Issues[0].Message, "1.0")
}
