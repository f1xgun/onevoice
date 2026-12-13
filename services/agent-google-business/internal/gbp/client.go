package gbp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Client is the GBP HTTP client. Each instance is bound to a single access token.
type Client struct {
	token          string
	httpClient     *http.Client
	ReviewsBaseURL string
}

// New creates a GBP client for the given access token.
func New(token string) *Client {
	return &Client{
		token:          token,
		httpClient:     &http.Client{Timeout: defaultHTTPTimeout},
		ReviewsBaseURL: defaultReviewsBaseURL,
	}
}

// doRequest performs an authenticated HTTP request to the Google API.
func (c *Client) doRequest(ctx context.Context, method, endpoint string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxGBPRespBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if len(respBody) > maxGBPRespBytes {
		return nil, fmt.Errorf("GBP response exceeds %d bytes", maxGBPRespBytes)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		var errResp ErrorResponse
		if json.Unmarshal(respBody, &errResp) == nil && errResp.Error.Message != "" {
			code := errResp.Error.Code
			if code == 0 {
				code = resp.StatusCode
			}
			return nil, &APIError{Code: code, Status: errResp.Error.Status, Message: errResp.Error.Message}
		}
		return nil, &APIError{Code: resp.StatusCode, Message: string(respBody)}
	}

	return respBody, nil
}

// GetReviews fetches up to limit reviews for a location (locationName format:
// "accounts/X/locations/Y"). Google caps page size at maxReviewLimit per
// request, so larger limits are satisfied by following NextPageToken across
// pages until limit reviews are collected or the API runs out. AverageRating
// and TotalReviewCount are taken from the first page (Google reports both as
// location-wide totals).
func (c *Client) GetReviews(ctx context.Context, locationName string, limit int) (*ListReviewsResponse, error) {
	if !ValidLocation(locationName) {
		return nil, fmt.Errorf("invalid GBP location name")
	}
	if limit <= 0 {
		limit = maxReviewLimit
	}

	out := &ListReviewsResponse{}
	var pageToken string
	for len(out.Reviews) < limit {
		pageSize := limit - len(out.Reviews)
		if pageSize > maxReviewLimit {
			pageSize = maxReviewLimit
		}

		endpoint := fmt.Sprintf("%s/v4/%s/reviews?pageSize=%d", c.ReviewsBaseURL, locationName, pageSize)
		if pageToken != "" {
			endpoint += "&pageToken=" + url.QueryEscape(pageToken)
		}

		body, err := c.doRequest(ctx, "GET", endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("get reviews: %w", err)
		}
		var page ListReviewsResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("parse reviews response: %w", err)
		}

		if out.AverageRating == 0 {
			out.AverageRating = page.AverageRating
		}
		if out.TotalReviewCount == 0 {
			out.TotalReviewCount = page.TotalReviewCount
		}
		out.Reviews = append(out.Reviews, page.Reviews...)

		pageToken = page.NextPageToken
		if pageToken == "" || len(page.Reviews) == 0 {
			break
		}
	}

	if len(out.Reviews) > limit {
		out.Reviews = out.Reviews[:limit]
	}
	return out, nil
}

// ReplyReview posts or updates a reply to a review.
func (c *Client) ReplyReview(ctx context.Context, reviewName, comment string) (*ReviewReply, error) {
	if ReviewLocation(reviewName) == "" {
		return nil, fmt.Errorf("invalid GBP review name")
	}
	payload := map[string]string{"comment": comment}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal reply: %w", err)
	}
	endpoint := fmt.Sprintf("%s/v4/%s/reply", c.ReviewsBaseURL, reviewName)
	body, err := c.doRequest(ctx, "PUT", endpoint, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("reply review: %w", err)
	}
	var reply ReviewReply
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil, fmt.Errorf("parse reply response: %w", err)
	}
	return &reply, nil
}

var resourceID = regexp.MustCompile("^[a-zA-Z0-9_-]+$")

func ValidLocation(name string) bool {
	account, ok := strings.CutPrefix(name, "accounts/")
	account, location, found := strings.Cut(account, "/locations/")
	return ok && found && resourceID.MatchString(account) && resourceID.MatchString(location)
}

// ReviewLocation returns the owning location or an empty string for a malformed resource.
func ReviewLocation(name string) string {
	location, id, ok := strings.Cut(name, "/reviews/")
	if !ok || !ValidLocation(location) || !resourceID.MatchString(id) {
		return ""
	}
	return location
}
