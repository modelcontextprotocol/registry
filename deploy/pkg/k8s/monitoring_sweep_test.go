package k8s

import (
	"regexp"
	"strings"
	"testing"
)

func TestSweepTrafficRecord(t *testing.T) {
	allow := regexp.MustCompile(sweepTrafficRecord)
	const prefix = "2026-12-17T23:49:46.596289465Z stderr F 2026/12/17 23:49:46 INFO "
	const record = prefix + "REGISTRY_SWEEP_TRAFFIC sweep=1797551386595 provider=npm requests=2830 throttled=2 retries=1 deferred=0"
	for _, provider := range []string{"cargo", "npm", "nuget", "pypi", "osv", "github", "gitlab", "docker", "ghcr", "quay", "mcr"} {
		if !allow.MatchString(strings.Replace(record, "npm", provider, 1)) {
			t.Errorf("dropped traffic for %s", provider)
		}
	}
	for _, rejected := range []string{
		prefix + "finding package=example",
		"extra " + record,
		record + " package=example",
		strings.Replace(record, "npm", "example", 1),
		strings.Replace(record, " F ", " P ", 1),
		strings.Replace(record, "2830", "example", 1),
		strings.TrimSuffix(record, " deferred=0"),
	} {
		if allow.MatchString(rejected) {
			t.Errorf("unexpectedly forwarded %q", rejected)
		}
	}
}
