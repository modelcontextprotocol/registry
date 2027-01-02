package v0_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/require"

	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func TestVersionHistoryPagination(t *testing.T) {
	db := database.NewTestDB(t)
	svc := service.NewRegistryService(db, config.NewConfig())
	const name = "com.example/history"
	now := time.Now().UTC()
	insert := func(server, version string, published time.Time, status model.Status) {
		t.Helper()
		_, err := db.CreateServer(t.Context(), nil, &apiv0.ServerJSON{
			Name: server, Version: version, Schema: model.CurrentSchemaURL, Description: "Example server",
		}, &apiv0.RegistryExtensions{PublishedAt: published, UpdatedAt: now, StatusChangedAt: now, Status: status})
		require.NoError(t, err)
	}
	insert(name, "0.1.0", now, model.StatusActive)
	insert(name, "2.0.0+build", now.Add(-time.Hour), model.StatusActive)
	insert(name, "1.0.0", now.Add(-time.Hour), model.StatusActive)
	insert(name, "0.0.1", now.Add(-time.Minute), model.StatusDeleted)
	insert(name+"-other", "1.0.0", now, model.StatusActive)

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("Test API", "1.0.0"))
	for _, prefix := range []string{"/v0", "/v0.1"} {
		v0.RegisterServersEndpoints(api, prefix, svc)
	}
	get := func(path string, status int) apiv0.ServerListResponse {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, status, w.Code, w.Body.String())
		var page apiv0.ServerListResponse
		if status == http.StatusOK {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
			require.Equal(t, len(page.Servers), page.Metadata.Count)
		}
		return page
	}
	for _, prefix := range []string{"/v0", "/v0.1"} {
		path := prefix + "/servers/" + url.PathEscape(name) + "/versions"
		first := get(path+"?limit=2", http.StatusOK)
		require.Len(t, first.Servers, 2)
		require.Equal(t, "0.1.0", first.Servers[0].Server.Version)
		require.Equal(t, "2.0.0+build", first.Servers[1].Server.Version)
		require.NotEmpty(t, first.Metadata.NextCursor)
		last := get(path+"?limit=1&cursor="+url.QueryEscape(first.Metadata.NextCursor), http.StatusOK)
		require.Len(t, last.Servers, 1)
		require.Equal(t, "1.0.0", last.Servers[0].Server.Version)
		require.Empty(t, last.Metadata.NextCursor)
		all := get(path+"?include_deleted=true&limit=2", http.StatusOK)
		require.Len(t, all.Servers, 2)
		require.Equal(t, model.StatusDeleted, all.Servers[1].Meta.Official.Status)
		end := get(path+"?include_deleted=true&limit=2&cursor="+url.QueryEscape(all.Metadata.NextCursor), http.StatusOK)
		require.Len(t, end.Servers, 2)
		require.Empty(t, end.Metadata.NextCursor)
		get(prefix+"/servers/"+url.PathEscape(name+"-other")+"/versions?cursor="+url.QueryEscape(first.Metadata.NextCursor), http.StatusUnprocessableEntity)
		for _, invalid := range []string{"limit=0", "limit=-1", "limit=101", "cursor=invalid", "cursor=" + url.QueryEscape(name+":bad:1")} {
			get(path+"?"+invalid, http.StatusUnprocessableEntity)
		}
	}

	for i := range 96 {
		insert(name, fmt.Sprintf("3.0.%d", i), now.Add(-2*time.Hour), model.StatusActive)
	}
	path := "/v0/servers/" + url.PathEscape(name) + "/versions"
	legacy := get(path+"?include_deleted=true", http.StatusOK)
	require.Len(t, legacy.Servers, 100)
	require.Empty(t, legacy.Metadata.NextCursor)
	insert(name, "3.0.96", now.Add(-2*time.Hour), model.StatusActive)
	exact := get(path, http.StatusOK)
	require.Len(t, exact.Servers, 100)
	require.Empty(t, exact.Metadata.NextCursor)
	insert(name, "3.0.97", now.Add(-2*time.Hour), model.StatusActive)
	page := get(path, http.StatusOK)
	require.Len(t, page.Servers, 100)
	require.NotEmpty(t, page.Metadata.NextCursor)
	tail := get(path+"?cursor="+url.QueryEscape(page.Metadata.NextCursor), http.StatusOK)
	require.Len(t, tail.Servers, 1)
	require.Empty(t, tail.Metadata.NextCursor)
	// An older publisher must not preview just the first page of a bulk update.
	get(path+"?include_deleted=true", http.StatusUnprocessableEntity)
	all := get(path+"?include_deleted=true&limit=100", http.StatusOK)
	require.Len(t, all.Servers, 100)
	require.NotEmpty(t, all.Metadata.NextCursor)
	// Internal operations still need a complete history, including withdrawn releases.
	history, err := svc.GetAllVersionsByServerName(t.Context(), name, true)
	require.NoError(t, err)
	require.Len(t, history, 102)

	// Withdrawing the anchor must not shift the boundary. Withdrawing all
	// remaining rows ends a traversal cleanly, unlike a missing initial page.
	anchor := page.Servers[len(page.Servers)-1].Server.Version
	lastURL := path + "?cursor=" + url.QueryEscape(page.Metadata.NextCursor)
	withdraw := func(version string) {
		t.Helper()
		_, err := db.SetServerStatus(t.Context(), nil, name, version, model.StatusDeleted, nil, false)
		require.NoError(t, err)
	}
	withdraw(anchor)
	after := get(lastURL, http.StatusOK)
	require.Equal(t, tail, after)
	withdraw(tail.Servers[0].Server.Version)
	empty := get(lastURL, http.StatusOK)
	require.Empty(t, empty.Servers)
	require.Empty(t, empty.Metadata.NextCursor)
}
