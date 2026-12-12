package platform

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

type scheduleDay struct {
	Day    string `json:"day"`
	Open   string `json:"open,omitempty"`
	Close  string `json:"close,omitempty"`
	Closed bool   `json:"closed"`
}

// ScheduleFromYandexSnapshot returns local hours in Monday-to-Sunday order.
// A JSON snapshot must be complete. Yandex's rendered text omits closed days.
func ScheduleFromYandexSnapshot(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	var byDay map[string]scheduleDay
	var err error
	if strings.HasPrefix(raw, "{") || strings.HasPrefix(raw, "[") {
		byDay, err = structuredYandexHours(raw)
	} else {
		byDay, err = renderedYandexHours(raw)
	}
	if err != nil {
		return nil, err
	}
	result := make([]scheduleDay, 0, len(dayOrder))
	for _, key := range dayOrder {
		d, ok := byDay[key]
		if !ok {
			return nil, fmt.Errorf("incomplete remote hours")
		}
		if d.Closed {
			result = append(result, scheduleDay{Day: key, Closed: true})
			continue
		}
		open, err := time.Parse("15:04", d.Open)
		if err != nil {
			return nil, fmt.Errorf("invalid opening time: %w", err)
		}
		closeTime, err := time.Parse("15:04", d.Close)
		if err != nil || !closeTime.After(open) {
			return nil, fmt.Errorf("invalid closing time for %s", key)
		}
		result = append(result, scheduleDay{Day: key, Open: open.Format("15:04"), Close: closeTime.Format("15:04")})
	}
	return json.Marshal(result)
}

func structuredYandexHours(raw string) (map[string]scheduleDay, error) {
	byDay := make(map[string]scheduleDay, len(dayOrder))
	if strings.HasPrefix(raw, "[") {
		var days []scheduleDay
		if err := json.Unmarshal([]byte(raw), &days); err != nil || len(days) != len(dayOrder) {
			return nil, fmt.Errorf("invalid remote week")
		}
		for _, d := range days {
			byDay[d.Day] = d
		}
		return byDay, nil
	}
	var source map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &source); err != nil || len(source) != len(dayOrder) {
		return nil, fmt.Errorf("invalid remote hours")
	}
	for _, key := range dayOrder {
		value := source[dayKeyToEnglish[key]]
		var d scheduleDay
		var interval string
		if json.Unmarshal(value, &interval) == nil {
			if interval == "closed" {
				d.Closed = true
			} else {
				d.Open, d.Close, _ = strings.Cut(interval, "-")
			}
		} else if err := json.Unmarshal(value, &d); err != nil {
			return nil, fmt.Errorf("decode remote day: %w", err)
		}
		byDay[key] = d
	}
	return byDay, nil
}

var renderedHoursGroup = regexp.MustCompile(`^([а-я]{2})(?:\s*-\s*([а-я]{2}))?\s+(?:(\d{1,2}:\d{2})\s*-\s*(\d{1,2}:\d{2})|(выходной|круглосуточно))$`)

func renderedYandexHours(raw string) (map[string]scheduleDay, error) {
	raw = strings.ToLower(strings.Join(strings.Fields(raw), " "))
	raw = strings.NewReplacer("–", "-", "—", "-", "ежедневно ", "пн-вс ").Replace(raw)
	if raw == "круглосуточно" {
		raw = "пн-вс " + raw
	}
	index := func(label string) int {
		return slices.IndexFunc(dayOrder, func(key string) bool { return strings.EqualFold(dayRU[key], label) })
	}
	byDay := make(map[string]scheduleDay, len(dayOrder))
	for _, group := range strings.Split(raw, ",") {
		m := renderedHoursGroup.FindStringSubmatch(strings.TrimSpace(group))
		if m == nil {
			return nil, fmt.Errorf("invalid rendered hours")
		}
		first := index(m[1])
		last := first
		if m[2] != "" {
			last = index(m[2])
		}
		if first < 0 || last < first {
			return nil, fmt.Errorf("invalid day range")
		}
		d := scheduleDay{Open: m[3], Close: m[4], Closed: m[5] == "выходной"}
		if m[5] == "круглосуточно" {
			// The weekly editor accepts only same-day times up to 23:59.
			d.Open, d.Close = "00:00", "23:59"
		}
		for _, key := range dayOrder[first : last+1] {
			if _, duplicate := byDay[key]; duplicate {
				return nil, fmt.Errorf("overlapping hours for %s", key)
			}
			byDay[key] = d
		}
	}
	for _, key := range dayOrder {
		if _, ok := byDay[key]; !ok {
			byDay[key] = scheduleDay{Closed: true}
		}
	}
	return byDay, nil
}
