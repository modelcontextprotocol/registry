package service

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// ErrRestoreBusy indicates that this replica is already processing a bulk restore.
var ErrRestoreBusy = errors.New("another bulk restore is in progress, retry shortly")

// ErrEditConflict indicates that the version changed after the caller read it.
var ErrEditConflict = errors.New("server version changed during edit")

// StatusChangeRequest represents a request to change a server's status
type StatusChangeRequest struct {
	Moderator     bool         `json:"-"` // Set only from authenticated global edit authority.
	NewStatus     model.Status `json:"newStatus"`
	StatusMessage *string      `json:"statusMessage,omitempty"`
}

// PublicationResult keeps publisher diagnostics out of stored server metadata.
type PublicationResult struct {
	apiv0.ServerResponse
	Validation *validators.ValidationResult `json:"validation,omitempty"`
}

// RegistryService defines the interface for registry operations
type RegistryService interface {
	// ListServers retrieve all servers with optional filtering
	ListServers(ctx context.Context, filter *database.ServerFilter, cursor string, limit int) ([]*apiv0.ServerResponse, string, error)
	// GetServerByName retrieve latest version of a server by server name
	GetServerByName(ctx context.Context, serverName string, includeDeleted bool) (*apiv0.ServerResponse, error)
	// GetServerByNameAndVersion retrieve specific version of a server by server name and version
	GetServerByNameAndVersion(ctx context.Context, serverName string, version string, includeDeleted bool) (*apiv0.ServerResponse, error)
	// ListServerVersions returns one page of version history, newest first.
	ListServerVersions(ctx context.Context, serverName string, includeDeleted bool, cursor string, limit int) ([]*apiv0.ServerResponse, string, error)
	// GetAllVersionsByServerName retrieve all versions of a server by server name
	GetAllVersionsByServerName(ctx context.Context, serverName string, includeDeleted bool) ([]*apiv0.ServerResponse, error)
	// GitHubServerOwnerID returns the ID allowed to maintain an existing server, or zero.
	GitHubServerOwnerID(ctx context.Context, serverName string) (int64, error)
	// PreviewPublication checks write policy without creating a version.
	PreviewPublication(ctx context.Context, req apiv0.ServerJSON) (*validators.ValidationResult, error)
	// CreateServer creates a new server version
	CreateServer(ctx context.Context, req *apiv0.ServerJSON) (*PublicationResult, error)
	// UpdateServer edits the previously read server version and optionally its status.
	UpdateServer(ctx context.Context, previous *apiv0.ServerResponse, req *apiv0.ServerJSON, statusChange *StatusChangeRequest) (*apiv0.ServerResponse, error)
	// UpdateServerStatus updates only the status metadata of a server version
	UpdateServerStatus(ctx context.Context, serverName, version string, statusChange *StatusChangeRequest) (*apiv0.ServerResponse, error)
	// UpdateAllVersionsStatus updates the status metadata of all versions of a server in a single transaction
	UpdateAllVersionsStatus(ctx context.Context, serverName string, statusChange *StatusChangeRequest) ([]*apiv0.ServerResponse, error)
}
