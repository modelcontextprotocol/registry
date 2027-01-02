package database

import (
	"testing"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/stretchr/testify/require"
)

func TestCatalogReader(t *testing.T) {
	db := NewTestDB(t).(*PostgreSQL)
	reader, err := NewCatalogReader(t.Context(), db.pool.Config().ConnString())
	require.NoError(t, err)
	defer reader.Close()
	require.EqualValues(t, 1, reader.pool.Config().MaxConns)
	var readOnly string
	require.NoError(t, reader.pool.QueryRow(t.Context(), "SHOW transaction_read_only").Scan(&readOnly))
	require.Equal(t, "on", readOnly)
	require.NoError(t, reader.VisitLatestRemoteServers(t.Context(), func(apiv0.ServerJSON) error { return nil }))
}
