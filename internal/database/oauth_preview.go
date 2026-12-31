package database

import (
	"net/http"

	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// OAuthPreview is a diagnostic on the admin plan only. In particular it cannot
// set HostedProtocols, the verified recommendation, a rule or an action ID.
type OAuthPreview struct {
	ListingKey string                `json:"listingKey"`
	Evidence   malware.OAuthEvidence `json:"evidence"`
	Repeated   bool                  `json:"repeated"`
}

func previousOAuth(prior *SweepPreview) map[int64]*OAuthPreview {
	var result map[int64]*OAuthPreview
	if prior != nil && !prior.OSVOnly && len(prior.Paused) == 0 && (prior.Verification == nil || len(prior.Verification.Paused) == 0) {
		for _, row := range prior.Decisions {
			if row.OAuth != nil && !row.RequiresApproval {
				if result == nil {
					result = make(map[int64]*OAuthPreview)
				}
				result[row.ID] = row.OAuth
			}
		}
	}
	return result
}

func (r previewRow) oauthPreview(s malware.Submission, previous *OAuthPreview, repeated bool) *OAuthPreview {
	if r.Listing == nil || r.UpdatedAt == nil || r.UpdatedAt.After(s.ObservedAt) || len(r.Listing.Remotes) != 1 || s.Safety.Blocks(r.Evidence) {
		return nil
	}
	remote := r.Listing.Remotes[0]
	if remote.Type != model.TransportTypeStreamableHTTP || len(remote.Headers) != 0 || malware.HostedHost(remote.URL) == "" {
		return nil
	}
	key := malware.HostedKey(r.Evidence.Server, r.Evidence.Version, *r.UpdatedAt, 0, remote)
	proof, ok := s.OAuth[key]
	if !ok || s.Hosted[key].Status != http.StatusUnauthorized {
		return nil
	}
	return &OAuthPreview{ListingKey: key, Evidence: proof, Repeated: repeated && previous != nil && previous.ListingKey == key && previous.Evidence == proof}
}
