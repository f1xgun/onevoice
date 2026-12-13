package vk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	vkapi "github.com/SevereCloud/vksdk/v3/api"
	"github.com/SevereCloud/vksdk/v3/object"
	"golang.org/x/time/rate"

	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/safefetch"
)

// imageFetcher downloads a validated image URL and returns the bytes plus the
// response Content-Type. *safefetch.Fetcher satisfies it; tests substitute a
// stub so the SSRF guard does not block loopback test servers.
type imageFetcher interface {
	Get(ctx context.Context, rawURL string) (body []byte, contentType string, err error)
}

// photoFetcher downloads caller-supplied image URLs with SSRF protection: the
// URL is an LLM tool argument, so it is validated (https-only, no internal
// addresses) and dialed through a screened client before the bytes are read.
// IPv4 is forced because the Yandex Cloud VMs the agent runs on have no IPv6
// route.
var photoFetcher imageFetcher = safefetch.New(safefetch.Options{
	Timeout:   vkHTTPTimeout,
	ForceIPv4: true,
})

// vkMentionRe matches the VK auto-prepended reply mention markup:
//
//	[club<id>|<name>]   community mention
//	[id<id>|<name>]     user mention
//	[public<id>|<name>] public-page mention
//
// VK's web UI inserts this prefix when the operator hits "Reply" on a
// comment. We strip it down to plain `<name>` so the operator (and the
// AI drafter) sees a normal sentence rather than wiki-style markup.
var vkMentionRe = regexp.MustCompile(`\[(?:club|id|public)\d+\|([^\]]+)\]`)

func cleanVKText(s string) string {
	if s == "" {
		return s
	}
	return strings.TrimSpace(vkMentionRe.ReplaceAllString(s, "$1"))
}

const maxUploadRespBytes = 1 << 20

// Client wraps the VK API for the OneVoice VK agent.
type Client struct {
	vk      *vkapi.VK
	limiter *rate.Limiter
}

// Clients are short-lived. Only the budget is shared, keyed without retaining tokens.
var tokenLimiters sync.Map // [sha256.Size]byte -> *rate.Limiter

// New creates a new Client with the given access token.
// A rate limiter of 3 requests/sec (burst 1) is applied to all VK API calls.
func New(accessToken string) *Client {
	vk := vkapi.NewVK(accessToken)
	vk.Client = &http.Client{Timeout: vkHTTPTimeout}
	key := sha256.Sum256([]byte(accessToken))
	limiter, _ := tokenLimiters.LoadOrStore(key, rate.NewLimiter(defaultRateLimitPerSec, defaultRateLimitBurst))
	return &Client{vk: vk, limiter: limiter.(*rate.Limiter)}
}

// NewWithBaseURL creates a Client pointing at a custom API base URL (for testing).
// The baseURL should end with a slash, e.g. "http://localhost:1234/method/".
func NewWithBaseURL(accessToken, baseURL string) *Client {
	vk := vkapi.NewVK(accessToken)
	vk.Client = &http.Client{Timeout: vkHTTPTimeout}
	vk.MethodURL = baseURL
	return &Client{
		vk:      vk,
		limiter: rate.NewLimiter(rate.Inf, defaultRateLimitBurst),
	}
}

// PublishPost publishes a post to a VK community wall.
// groupID should be the owner_id (negative for communities, e.g. "-123456").
func (c *Client) PublishPost(ctx context.Context, groupID, text string) (int64, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return 0, err
	}
	resp, err := c.vk.WallPost(vkapi.Params{
		"owner_id": groupID,
		"message":  text,
	}.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("vk wall.post: %w", err)
	}
	return int64(resp.PostID), nil
}

// PostPhoto downloads an image from photoURL, uploads it to VK,
// then publishes a wall post with the photo attachment and optional caption.
func (c *Client) PostPhoto(ctx context.Context, groupID, photoURL, caption string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	imageBytes, ct, err := photoFetcher.Get(ctx, photoURL)
	if err != nil {
		return 0, fmt.Errorf("vk: download image: %w", err)
	}
	if !strings.HasPrefix(ct, "image/") {
		return 0, fmt.Errorf("vk: unexpected content-type %q, expected image/*", ct)
	}

	numericID := strings.TrimPrefix(groupID, "-")
	groupIDInt, err := strconv.Atoi(numericID)
	if err != nil {
		return 0, fmt.Errorf("vk: invalid group_id %q: %w", groupID, err)
	}

	photos, err := c.uploadWallPhoto(ctx, groupIDInt, imageBytes)
	if err != nil {
		return 0, fmt.Errorf("vk photos.saveWallPhoto: %w", err)
	}
	if len(photos) == 0 {
		return 0, fmt.Errorf("vk: no photos returned from VK")
	}

	attachment := fmt.Sprintf("photo%d_%d", photos[0].OwnerID, photos[0].ID)
	if err := c.limiter.Wait(ctx); err != nil {
		return 0, err
	}
	wallResp, err := c.vk.WallPost(vkapi.Params{
		"owner_id":    "-" + strconv.Itoa(groupIDInt),
		"message":     caption,
		"attachments": attachment,
	}.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("vk wall.post (photo): %w", err)
	}
	return int64(wallResp.PostID), nil
}

// The SDK upload helper uses Client.Post without a context. Bind each step
// to the same deadline, including the multipart upload between VK API calls.
func (c *Client) uploadWallPhoto(ctx context.Context, groupID int, image []byte) (vkapi.PhotosSaveWallPhotoResponse, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	server, err := c.vk.PhotosGetWallUploadServer(vkapi.Params{"group_id": groupID}.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("photo", "photo.jpeg")
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(image); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.UploadURL, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := c.vk.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vk photo upload: HTTP %d", resp.StatusCode)
	}
	var uploaded object.PhotosWallUploadResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxUploadRespBytes)).Decode(&uploaded); err != nil {
		return nil, err
	}
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	return c.vk.PhotosSaveWallPhoto(vkapi.Params{
		"group_id": groupID, "server": uploaded.Server, "photo": uploaded.Photo, "hash": uploaded.Hash,
	}.WithContext(ctx))
}

// SchedulePost publishes a postponed post to a VK community wall.
// VK holds the post and automatically publishes it at publishDate (Unix timestamp).
func (c *Client) SchedulePost(ctx context.Context, groupID, text string, publishDate int64) (int64, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return 0, err
	}
	resp, err := c.vk.WallPost(vkapi.Params{
		"owner_id":     groupID,
		"message":      text,
		"publish_date": publishDate,
	}.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("vk wall.post (scheduled): %w", err)
	}
	return int64(resp.PostID), nil
}

// UpdateGroupInfo updates the description of a VK community.
// groupID may be negative (e.g. "-123456") or bare numeric string ("123456").
func (c *Client) UpdateGroupInfo(ctx context.Context, groupID, description string) error {
	if err := c.limiter.Wait(ctx); err != nil {
		return err
	}
	numericID := strings.TrimPrefix(groupID, "-")
	id, err := strconv.ParseInt(numericID, 10, 64)
	if err != nil {
		return fmt.Errorf("vk: invalid group_id %q: %w", groupID, err)
	}

	_, err = c.vk.GroupsEdit(vkapi.Params{
		"group_id":    id,
		"description": description,
	}.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("vk groups.edit: %w", err)
	}
	return nil
}

// GetComments retrieves comments from a specific VK wall post.
// groupID should be the owner_id (negative for communities, e.g. "-123456").
// postID is required by VK API.
func (c *Client) GetComments(ctx context.Context, groupID string, postID, count int) ([]map[string]interface{}, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	resp, err := c.vk.WallGetCommentsExtended(vkapi.Params{
		"owner_id":           groupID,
		"post_id":            postID,
		"count":              count,
		"thread_items_count": 10,
	}.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("vk wall.getComments: %w", err)
	}

	// Extended responses contain the names of authors on this owned wall,
	// including thread authors. Resolve in one request rather than per comment.
	authors := make(map[int]string, len(resp.Profiles)+len(resp.Groups))
	for _, profile := range resp.Profiles {
		name := strings.TrimSpace(strings.TrimSpace(profile.FirstName) + " " + strings.TrimSpace(profile.LastName))
		switch profile.Deactivated {
		case "deleted":
			name = "Удалённый аккаунт ВКонтакте"
		case "banned":
			name = "Заблокированный аккаунт ВКонтакте"
		}
		authors[profile.ID] = name
	}
	for _, group := range resp.Groups {
		authors[-group.ID] = strings.TrimSpace(group.Name)
	}

	ownerID, _ := strconv.Atoi(groupID)
	comments := make([]map[string]interface{}, 0, len(resp.Items))
	for _, item := range resp.Items {
		if item.ReplyToComment > 0 {
			continue
		}
		buildRow := func(entry rowSource) map[string]interface{} {
			r := map[string]interface{}{
				"id":      entry.id,
				"text":    cleanVKText(entry.text),
				"date":    entry.date,
				"from_id": entry.fromID,
				"author":  domain.VKReviewAuthorName(authors[entry.fromID], int64(entry.fromID)),
				"post_id": postID,
			}
			var latestReply, latestReplyAt int
			var latestReplyText string
			for _, t := range item.Thread.Items {
				if t.FromID != ownerID || t.Date <= entry.date {
					continue
				}
				target := t.ReplyToComment
				if target == 0 {
					target = item.ID
				}
				if target == entry.id && t.Date >= latestReplyAt {
					latestReply = t.ID
					latestReplyAt = t.Date
					latestReplyText = t.Text
				}
			}
			if latestReply > 0 {
				r["reply"] = cleanVKText(latestReplyText)
				r["reply_id"] = latestReply
				r["reply_date"] = latestReplyAt
			}
			return r
		}

		comments = append(comments, buildRow(rowSource{
			id: item.ID, text: item.Text, date: item.Date, fromID: item.FromID,
		}))
		for _, t := range item.Thread.Items {
			if t.FromID == ownerID {
				continue
			}
			comments = append(comments, buildRow(rowSource{
				id: t.ID, text: t.Text, date: t.Date, fromID: t.FromID,
			}))
		}
	}
	return comments, nil
}

// rowSource is the minimal projection of a wall comment that we use to
// build a sync row — kept private and tiny since it only feeds buildRow.
type rowSource struct {
	id, date, fromID int
	text             string
}

// ReplyComment creates a threaded reply to a wall comment.
// groupID should be the owner_id (negative for communities, e.g. "-123456").
//
// `from_group` carries the *positive* community ID — per VK docs since v5.67
// it is the identifier of the community on whose behalf the comment is
// published, NOT a boolean flag. Passing the positive form of owner_id
// makes wall.createComment publish the reply as the community itself,
// which is what the integration's community access token is authorized to do.
// Without it (or with a stray `1`, which would be club1 of vk.com itself),
// VK rejects with "Method is not available for this profile type".
func (c *Client) ReplyComment(ctx context.Context, groupID string, postID, commentID int, text string) (int, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return 0, err
	}
	fromGroup := strings.TrimPrefix(groupID, "-")
	resp, err := c.vk.WallCreateComment(vkapi.Params{
		"owner_id":         groupID,
		"post_id":          postID,
		"message":          text,
		"reply_to_comment": commentID,
		"from_group":       fromGroup,
	}.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("vk wall.createComment: %w", err)
	}
	return resp.CommentID, nil
}

// DeleteComment removes a comment from a wall post.
// groupID should be the owner_id (negative for communities, e.g. "-123456").
func (c *Client) DeleteComment(ctx context.Context, groupID string, commentID int) error {
	if err := c.limiter.Wait(ctx); err != nil {
		return err
	}
	_, err := c.vk.WallDeleteComment(vkapi.Params{
		"owner_id":   groupID,
		"comment_id": commentID,
	}.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("vk wall.deleteComment: %w", err)
	}
	return nil
}

// GetCommunityInfo fetches community metadata: name, description, members count, links.
// groupID may be negative (e.g. "-123456") or bare numeric string ("123456").
func (c *Client) GetCommunityInfo(ctx context.Context, groupID string) (map[string]interface{}, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	numericID := strings.TrimPrefix(groupID, "-")

	resp, err := c.vk.GroupsGetByID(vkapi.Params{
		"group_id": numericID,
		"fields":   "description,members_count,status,site,links,counters",
	}.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("vk groups.getById: %w", err)
	}
	if len(resp.Groups) == 0 {
		return nil, fmt.Errorf("vk: community not found for group_id %s", groupID)
	}

	g := resp.Groups[0]
	info := map[string]interface{}{
		"name":          g.Name,
		"screen_name":   g.ScreenName,
		"description":   g.Description,
		"members_count": g.MembersCount,
		"status":        g.Status,
		"site":          g.Site,
		"photo":         g.Photo200,
	}

	if len(g.Links) > 0 {
		links := make([]map[string]interface{}, 0, len(g.Links))
		for _, l := range g.Links {
			links = append(links, map[string]interface{}{
				"id":   l.ID,
				"url":  l.URL,
				"name": l.Name,
			})
		}
		info["links"] = links
	}

	return info, nil
}

// GetWallPosts fetches recent wall posts with engagement stats.
// groupID should be the owner_id (negative for communities, e.g. "-123456").
func (c *Client) GetWallPosts(ctx context.Context, groupID string, count int) (posts []map[string]interface{}, total int, err error) {
	if waitErr := c.limiter.Wait(ctx); waitErr != nil {
		return nil, 0, waitErr
	}
	resp, err := c.vk.WallGet(vkapi.Params{
		"owner_id": groupID,
		"count":    count,
	}.WithContext(ctx))
	if err != nil {
		return nil, 0, fmt.Errorf("vk wall.get: %w", err)
	}

	posts = make([]map[string]interface{}, 0, len(resp.Items))
	for _, item := range resp.Items {
		post := map[string]interface{}{
			"id":       item.ID,
			"text":     item.Text,
			"date":     item.Date,
			"likes":    item.Likes.Count,
			"comments": item.Comments.Count,
			"reposts":  item.Reposts.Count,
			"views":    item.Views.Count,
		}
		posts = append(posts, post)
	}
	return posts, resp.Count, nil
}
