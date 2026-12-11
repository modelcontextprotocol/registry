package usage

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A label is stored with each published version and not rewritten, so a
// package type the prototype never knew needs its name before it is published.
func TestPackageTypeLabelsCoverRubyGems(t *testing.T) {
	assert.Equal(t, "RubyGems", typeLabel([]string{"rubygems"}, nil))
	assert.Equal(t, []string{"RubyGems", "Remote (HTTP)"}, offerLabels([]string{"rubygems"}, []string{"streamable-http"}))
}
