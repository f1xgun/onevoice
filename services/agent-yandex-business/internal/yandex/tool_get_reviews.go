package yandex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/playwright-community/playwright-go"
)

// yandexStarsTenthsScale: Yandex encodes the rating as a BEM modifier on
// `StarsRating_value_N` where N is a tenths value (0..10) — 10 = 5★. Even
// values divide cleanly by this scale into 1–5 integers; odd values are
// half-stars and pass through as the raw tenths string so the LLM still has
// signal. yandexStarsMaxTenths bounds the valid range.
const (
	yandexStarsTenthsScale = 2
	yandexStarsMaxTenths   = 10
)

// yandexBEMStarsValueRe captures the numeric rating embedded in Yandex's
// StarsRating BEM class — e.g. `StarsRating_value_10` for 5★ (tenths scale).
var yandexBEMStarsValueRe = regexp.MustCompile(`StarsRating_value_(\d+)`)

var loadMoreSelectors = []string{
	"[data-testid='load-more-reviews']",
	"button:has-text('Показать ещё')",
	"button:has-text('Ещё отзывы')",
	"[class*='LoadMore'] button",
}

func clickLoadMoreReviews(page playwright.Page) bool {
	for _, sel := range loadMoreSelectors {
		btn := page.Locator(sel).First()
		if visible, err := btn.IsVisible(); err == nil && visible {
			if err := btn.Click(playwright.LocatorClickOptions{Timeout: playwright.Float(uiPollTimeoutMs)}); err == nil {
				return true
			}
		}
	}
	return false
}

// GetReviews scrapes reviews from Yandex.Business reviews page.
func (bb *BusinessBrowser) GetReviews(ctx context.Context, limit int) ([]map[string]interface{}, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > maxBatchLimit {
		limit = maxBatchLimit
	}

	var reviews []map[string]interface{}
	err := bb.runStep(ctx, "getReviews", 3, func(page playwright.Page) error {
		reviewsURL := bb.baseURL() + "/reviews"
		if _, err := page.Goto(reviewsURL, playwright.PageGotoOptions{
			WaitUntil: playwright.WaitUntilStateNetworkidle,
			Timeout:   playwright.Float(pageNavTimeoutMs),
		}); err != nil {
			debugScreenshot(page, "reviews_navigate_error")
			return fmt.Errorf("navigate to reviews: %w", err)
		}
		debugScreenshot(page, "reviews_after_navigate")

		closePopups(page)

		if err := bb.guardSession(page); err != nil {
			debugScreenshot(page, "reviews_session_expired")
			return err
		}
		humanDelay()

		containerSelectors := []string{
			".ReviewsPage-ReviewsList",
			"[data-testid='reviews-list']",
			".reviews-list",
			"[class*='ReviewsList']",
			"[class*='reviews-list']",
		}
		containerFound := false
		for _, sel := range containerSelectors {
			err := page.Locator(sel).First().WaitFor(playwright.LocatorWaitForOptions{
				Timeout: playwright.Float(primaryActionTimeoutMs),
			})
			if err == nil {
				containerFound = true
				break
			}
		}
		if !containerFound {
			debugScreenshot(page, "reviews_no_container")
			reviews = []map[string]interface{}{}
			return nil
		}

		reviews = make([]map[string]interface{}, 0, limit)
		seen := make(map[string]struct{})
		for len(reviews) < limit {
			cards, err := scrapeReviewCards(page)
			if err != nil {
				return fmt.Errorf("scrape review cards: %w", err)
			}

			added := 0
			for _, card := range cards {
				key, _ := card["id"].(string)
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				reviews = append(reviews, card)
				added++
			}

			if len(reviews) >= limit || added == 0 {
				break
			}

			if !clickLoadMoreReviews(page) {
				break
			}
			humanDelay()
		}

		if len(reviews) > limit {
			reviews = reviews[:limit]
		}
		return nil
	})
	return reviews, err
}

// scrapeReviewCards extracts review data from every currently-rendered review
// card. It re-reads the full card list on each call (callers invoke it after a
// "load more" click), so the returned slice always reflects the whole rendered
// DOM in document order. Each card carries a stable "id" from reviewExternalID:
// the real data-review-id when present, or a content-derived hash otherwise.
// The id is the natural key the review pipeline upserts on, so it must identify
// the same review across sync ticks regardless of its position in the list.
func scrapeReviewCards(page playwright.Page) ([]map[string]interface{}, error) { //nolint:unparam // error return reserved for future DOM validation errors
	cardSelectors := []string{
		".Review",
		"[data-testid='review-card']",
		".review-card",
		"[class*='ReviewCard']",
		"[class*='review-item']",
	}

	var cards []playwright.Locator
	for _, sel := range cardSelectors {
		all, err := page.Locator(sel).All()
		if err == nil && len(all) > 0 {
			cards = all
			break
		}
	}
	if len(cards) == 0 {
		return nil, nil
	}

	results := make([]map[string]interface{}, 0, len(cards))
	for _, card := range cards {
		review := map[string]interface{}{}

		review["rating"] = extractRating(card)

		authorSelectors := []string{
			".Review-UserName",
			"[data-testid='review-author']",
			".review-author",
			"[class*='Author']",
			"[class*='author']",
		}
		author := extractText(card, authorSelectors, "Unknown")
		review["author"] = author

		textSelectors := []string{
			".Review-Text",
			"[data-testid='review-text']",
			".review-text",
			"[class*='ReviewText']",
			"[class*='review-body']",
		}
		text := extractText(card, textSelectors, "")
		review["text"] = text
		review["reply"] = extractText(card, ownerResponseSelectors, "")

		dateSelectors := []string{
			".Review-Date",
			"[data-testid='review-date']",
			".review-date",
			"[class*='Date']",
			"time",
		}
		date := extractText(card, dateSelectors, "")
		review["date"] = date

		dataReviewID, _ := card.GetAttribute("data-review-id")
		review["id"] = reviewExternalID(dataReviewID, author, date, text)

		results = append(results, review)
	}
	return results, nil
}

// reviewExternalID returns the stable key a scraped review is persisted under.
// It prefers the real data-review-id (which the reply tool needs to locate the
// card) and otherwise derives a content hash from the author, date and body so
// the key tracks the same review across sync ticks. A position-derived key
// would shift when a newer review is posted above, causing one review's content
// to overwrite a different review's stored document.
func reviewExternalID(dataReviewID, author, dateText, bodyText string) string {
	if strings.TrimSpace(dataReviewID) != "" {
		return dataReviewID
	}
	sum := sha256.Sum256([]byte(author + "\x00" + dateText + "\x00" + bodyText))
	return "yreview-" + hex.EncodeToString(sum[:])[:16]
}

// extractText tries multiple selectors on a parent locator and returns the first non-empty text.
func extractText(parent playwright.Locator, selectors []string, fallback string) string {
	for _, sel := range selectors {
		// Optional nodes (especially replies) must not incur Playwright's
		// default auto-wait for every missing selector on every card.
		texts, err := parent.Locator(sel).AllTextContents()
		if err != nil {
			continue
		}
		for _, text := range texts {
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				return trimmed
			}
		}
	}
	return fallback
}

// extractRating extracts the 1–5 star rating from a review card. Yandex.Business
// encodes the value as a BEM modifier on .StarsRating (e.g.
// `StarsRating_value_10` for 5★ on a tenths scale), so we read the class
// attribute and divide by 2. Falls back to data-rating / aria-label / text for
// any DOM that pre-dates the BEM stars markup.
func extractRating(card playwright.Locator) interface{} {
	ratingSelectors := []string{
		"[class*='StarsRating']",
		"[data-testid='review-rating']",
		"[class*='Rating']",
		"[class*='rating']",
		"[class*='stars']",
	}
	for _, sel := range ratingSelectors {
		loc := card.Locator(sel).First()
		if class, err := loc.GetAttribute("class"); err == nil && class != "" {
			if m := yandexBEMStarsValueRe.FindStringSubmatch(class); m != nil {
				return parseYandexStarsTenths(m[1])
			}
		}
		if val, err := loc.GetAttribute("data-rating"); err == nil && val != "" {
			return val
		}
		if val, err := loc.GetAttribute("aria-label"); err == nil && val != "" {
			return val
		}
		if text, err := loc.TextContent(); err == nil && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return nil
}

// parseYandexStarsTenths converts the tenths-of-a-star value encoded in
// `StarsRating_value_N` (range 0..10) to a 1–5 star integer when even, or
// returns the raw tenths string when half-stars are present (e.g. "9" → "4.5")
// or the value is out of range. The LLM gets either a clean star integer or a
// pass-through it can still reason about.
func parseYandexStarsTenths(tenths string) interface{} {
	n, err := strconv.Atoi(tenths)
	if err != nil || n < 0 || n > yandexStarsMaxTenths {
		return tenths
	}
	if n%yandexStarsTenthsScale == 0 {
		return n / yandexStarsTenthsScale
	}
	return tenths
}
