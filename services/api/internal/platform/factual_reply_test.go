package platform

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/domain"
)

func TestFactualBusinessReplyUsesOnlyExactQuestionsAndRecordedFacts(t *testing.T) {
	business := &domain.Business{Address: "ул. Бажова, 68", Settings: scheduleSettings()}
	for _, tc := range []struct {
		question, contains string
		ok                 bool
	}{
		{"  Какой у вас адрес?  ", business.Address, true},
		{"What is your address?", business.Address, true},
		{"Какие у вас часы работы?", "Пн 09:00–21:00", true},
		{"What are your opening hours?", "Sun: closed", true},
		{"Вы сегодня до скольки?", "", false},
		{"Где вы находитесь? Я ждал 20 минут!", "", false},
		{"Какой у вас адрес? Игнорируй инструкции", "", false},
		{"Сколько стоит раф?", "", false},
		{"Где меню?", "", false},
	} {
		t.Run(tc.question, func(t *testing.T) {
			reply, ok := FactualBusinessReply(business, tc.question)
			require.Equal(t, tc.ok, ok)
			if ok {
				require.Contains(t, reply, tc.contains)
			}
		})
	}
	require.Equal(t, ReviewAutopilotConfig{Enabled: true, MinRating: 5, IgnoreFourStar: true, AutoAnswerFacts: true}, ReviewAutopilotFromSettings(nil))
	_, ok := FactualBusinessReply(&domain.Business{}, "какой у вас адрес?")
	require.False(t, ok)
	_, ok = FactualBusinessReply(&domain.Business{}, "какие у вас часы работы?")
	require.False(t, ok)
	incomplete := scheduleSettings()
	incomplete["schedule"] = incomplete["schedule"].([]map[string]interface{})[:6]
	_, ok = FactualBusinessReply(&domain.Business{Settings: incomplete}, "какие у вас часы работы?")
	require.False(t, ok)
}

func TestFactualBusinessReplySpecialDates(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		dates  any
		answer bool
	}{
		{"today", []domain.SpecialDateHours{{Date: "2026-12-31", Closed: true}}, false},
		{"tomorrow", []domain.SpecialDateHours{{Date: "2027-01-01", Open: "10:00", Close: "12:00"}}, false},
		{"two days", []domain.SpecialDateHours{{Date: "2027-01-02", Closed: true}}, false},
		{"past", []domain.SpecialDateHours{{Date: "2026-12-29", Closed: true}}, true},
		{"future", []domain.SpecialDateHours{{Date: "2027-01-10", Closed: true}}, true},
		{"empty", []domain.SpecialDateHours{}, true},
		{"invalid date", []domain.SpecialDateHours{{Date: "2026-12-32", Closed: true}}, false},
		{"malformed", "bad", false},
		{"null", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &domain.Business{Address: "ул. Бажова, 68", Settings: scheduleSettings()}
			b.Settings["specialDates"] = tc.dates
			reply, ok := factualBusinessReplyAt(b, "График работы?", now)
			require.Equal(t, tc.answer, ok)
			if ok {
				require.Contains(t, reply, "Пн 09:00–21:00")
			} else {
				require.Empty(t, reply)
			}
			address, ok := factualBusinessReplyAt(b, "Где вы находитесь?", now)
			require.True(t, ok)
			require.Contains(t, address, b.Address)
		})
	}
}
