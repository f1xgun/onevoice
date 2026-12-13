package service

import (
	"bytes"
	"sort"
	"strings"

	"github.com/f1xgun/onevoice/services/api/internal/platform"
)

// computeDrift compares the STORED snapshot (built by platform.SyncedSnapshot
// through the writer's own formatters) against the REMOTE snapshot read back
// from the platform, and returns the sorted set of synced fields that differ.
//
// Only fields present in BOTH maps are compared: stored carries exactly the
// fields OneVoice writes to this platform, and a field the remote fetch did not
// return is treated as "unknown", never drift. Each field is normalized through
// the rule that matches how the writer serializes it, so a value we just pushed
// never reads back as drift (the core false-positive guard).
func computeDrift(_ string, stored, remote map[string]string) []string {
	var drift []string
	for field, storedVal := range stored {
		remoteVal, ok := remote[field]
		if !ok {
			continue
		}
		if fieldDrifted(field, storedVal, remoteVal) {
			drift = append(drift, field)
		}
	}
	sort.Strings(drift)
	return drift
}

// fieldDrifted reports whether one synced field differs after per-field
// normalization.
func fieldDrifted(field, stored, remote string) bool {
	switch field {
	case platform.FieldWebsite:
		return normalizeWebsite(stored) != normalizeWebsite(remote)
	case platform.FieldSchedule:
		return scheduleDrift(stored, remote)
	default:
		return normalizeText(stored) != normalizeText(remote)
	}
}

// normalizeText collapses all whitespace runs (incl. newlines) to single
// spaces, trims, and case-folds. Case + surrounding/interstitial whitespace are
// deliberately ignored so cosmetic differences never surface as drift.
func normalizeText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// URL scheme prefixes stripped during website normalization (named consts so
// the URL-literal linter is satisfied — these are prefixes, not endpoints).
const (
	schemePrefixHTTPS = "https://"
	schemePrefixHTTP  = "http://"
)

// normalizeWebsite strips the scheme and a trailing slash and case-folds so
// "https://example.com/" and "example.com" compare equal — VK echoes the
// canonicalized form back from groups.getById.
func normalizeWebsite(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, schemePrefixHTTPS)
	s = strings.TrimPrefix(s, schemePrefixHTTP)
	s = strings.TrimSuffix(s, "/")
	return s
}

// Both sides must describe a known week. Cosmetic grouping and padding
// disappear when the same parser used for adoption normalizes each day.
func scheduleDrift(storedJSON, remoteRendered string) bool {
	if storedJSON == "" || remoteRendered == "" {
		return false
	}
	stored, err := platform.ScheduleFromYandexSnapshot(storedJSON)
	if err != nil {
		return false
	}
	remote, err := platform.ScheduleFromYandexSnapshot(remoteRendered)
	return err == nil && !bytes.Equal(stored, remote)
}
