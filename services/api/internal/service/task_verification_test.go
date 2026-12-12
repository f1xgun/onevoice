package service

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/services/api/internal/platform"
)

func TestCompareVerificationRequiresEveryFieldAndExactValue(t *testing.T) {
	tests := []struct {
		name             string
		expected, remote map[string]string
		status           string
		mismatch         []string
	}{
		{name: "exact", expected: map[string]string{"title": "Cafe", "description": "Line 1\nLine 2"}, remote: map[string]string{"title": "Cafe", "description": "Line 1\nLine 2"}, status: domain.VerificationVerified},
		{name: "missing is unverifiable", expected: map[string]string{"title": "Cafe", "phone": "123"}, remote: map[string]string{"title": "Cafe"}, status: domain.VerificationUnverifiable},
		{name: "case remains mismatch", expected: map[string]string{"title": "Cafe"}, remote: map[string]string{"title": "cafe"}, status: domain.VerificationMismatch, mismatch: []string{"title"}},
		{name: "url is exact", expected: map[string]string{"website": "https://example.test/"}, remote: map[string]string{"website": "example.test"}, status: domain.VerificationMismatch, mismatch: []string{"website"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, mismatch := CompareVerification(tt.expected, tt.remote)
			assert.Equal(t, tt.status, status)
			assert.Equal(t, tt.mismatch, mismatch)
		})
	}
}

func TestVerificationIntentKeepsUnreadableVKPhone(t *testing.T) {
	expected, target, status := platform.VerificationIntent("vk", "sync_info", map[string]interface{}{"group_id": "42", "title": "Cafe", "phone": "+7 900"})
	assert.Equal(t, domain.VerificationPending, status)
	assert.Equal(t, "42", target)
	assert.Equal(t, "+7 900", expected[platform.FieldPhone])
}

func TestVerificationIntentSyncAndRetry(t *testing.T) {
	for _, tc := range []struct {
		platformID, taskType string
		input                map[string]string
		want                 map[string]string
	}{
		{"vk", "sync_info", map[string]string{"group_id": "42", "title": "Cafe", "description": "", "phone": "+7"}, map[string]string{"title": "Cafe", "description": "", "phone": "+7"}},
		{"telegram", "sync_title", map[string]string{"channel_id": "42", "name": "Cafe"}, map[string]string{"title": "Cafe"}},
		{"telegram", "sync_description", map[string]string{"channel_id": "42", "description": ""}, map[string]string{"description": ""}},
		{"yandex_business", "sync_hours", map[string]string{"permalink": "42", "hours": "09-17"}, map[string]string{platform.FieldSchedule: "09-17"}},
	} {
		t.Run(tc.taskType, func(t *testing.T) {
			retry := make(map[string]any, len(tc.input))
			for k, v := range tc.input {
				retry[k] = v
			}
			for _, input := range []any{tc.input, retry} {
				got, target, status := platform.VerificationIntent(tc.platformID, tc.taskType, input)
				assert.Equal(t, tc.want, got)
				assert.Equal(t, "42", target)
				assert.Equal(t, domain.VerificationPending, status)
			}
		})
	}
}
