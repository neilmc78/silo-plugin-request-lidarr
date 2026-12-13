// Package lidarr is a small client for the parts of Lidarr's v1 API the
// request router uses.
package lidarr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrUnauthorized means Lidarr refused the API key.
var ErrUnauthorized = errors.New("lidarr refused the API key")

// ErrNotFound means Lidarr has no such record.
var ErrNotFound = errors.New("not found in Lidarr")

// APIError is a request Lidarr answered with an error it explains.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("lidarr answered HTTP %d", e.Status)
	}
	return fmt.Sprintf("lidarr answered HTTP %d: %s", e.Status, e.Message)
}

// Client talks to one Lidarr server.
type Client struct {
	base string
	key  string
	http *http.Client
}

// New returns a client for the Lidarr at baseURL (with any URL base path).
func New(baseURL, apiKey string) *Client {
	return &Client{
		base: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		key:  strings.TrimSpace(apiKey),
		http: &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	if c.base == "" {
		return errors.New("no Lidarr URL configured")
	}
	u := c.base + "/api/v1" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode >= 500:
		return fmt.Errorf("lidarr answered HTTP %d", resp.StatusCode)
	case resp.StatusCode >= 400:
		return &APIError{Status: resp.StatusCode, Message: errorMessage(data)}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("reading Lidarr's answer: %w", err)
	}
	return nil
}

// errorMessage pulls the explanation out of a Lidarr error body: either a
// {"message": ...} object or a list of validation failures.
func errorMessage(data []byte) string {
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &obj) == nil && obj.Message != "" {
		return obj.Message
	}
	var failures []struct {
		ErrorMessage string `json:"errorMessage"`
	}
	if json.Unmarshal(data, &failures) == nil {
		var msgs []string
		for _, f := range failures {
			if f.ErrorMessage != "" {
				msgs = append(msgs, f.ErrorMessage)
			}
		}
		return strings.Join(msgs, "; ")
	}
	return strings.TrimSpace(string(data))
}

// Status checks the URL and key.
func (c *Client) Status(ctx context.Context) (string, error) {
	var out struct {
		Version string `json:"version"`
	}
	err := c.do(ctx, http.MethodGet, "/system/status", nil, nil, &out)
	return out.Version, err
}

// RootFolder is one of Lidarr's music root folders.
type RootFolder struct {
	ID                       int    `json:"id"`
	Name                     string `json:"name"`
	Path                     string `json:"path"`
	DefaultQualityProfileID  int    `json:"defaultQualityProfileId"`
	DefaultMetadataProfileID int    `json:"defaultMetadataProfileId"`
}

// RootFolders lists the root folders.
func (c *Client) RootFolders(ctx context.Context) ([]RootFolder, error) {
	var out []RootFolder
	err := c.do(ctx, http.MethodGet, "/rootfolder", nil, nil, &out)
	return out, err
}

// Profile is a quality or metadata profile.
type Profile struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// QualityProfiles lists the quality profiles.
func (c *Client) QualityProfiles(ctx context.Context) ([]Profile, error) {
	var out []Profile
	err := c.do(ctx, http.MethodGet, "/qualityprofile", nil, nil, &out)
	return out, err
}

// MetadataProfiles lists the metadata profiles.
func (c *Client) MetadataProfiles(ctx context.Context) ([]Profile, error) {
	var out []Profile
	err := c.do(ctx, http.MethodGet, "/metadataprofile", nil, nil, &out)
	return out, err
}

// Statistics are an album's track counts in Lidarr.
type Statistics struct {
	TrackFileCount  int `json:"trackFileCount"`
	TrackCount      int `json:"trackCount"`
	TotalTrackCount int `json:"totalTrackCount"`
}

// Album is an album as Lidarr reports it. Lookup results carry the whole
// document, which is posted back to add the album, so it is kept raw too.
type Album struct {
	ID             int         `json:"id"`
	Title          string      `json:"title"`
	ForeignAlbumID string      `json:"foreignAlbumId"`
	Monitored      bool        `json:"monitored"`
	ArtistID       int         `json:"artistId"`
	Statistics     *Statistics `json:"statistics,omitempty"`

	raw map[string]any
}

// AlbumByForeignID returns the library album for a MusicBrainz release group,
// or nil when Lidarr does not have it.
func (c *Client) AlbumByForeignID(ctx context.Context, mbid string) (*Album, error) {
	var out []Album
	if err := c.do(ctx, http.MethodGet, "/album", url.Values{"foreignAlbumId": {mbid}}, nil, &out); err != nil {
		return nil, err
	}
	for i := range out {
		if strings.EqualFold(out[i].ForeignAlbumID, mbid) && out[i].ID > 0 {
			return &out[i], nil
		}
	}
	return nil, nil
}

// Album returns one library album; ErrNotFound when it was removed.
func (c *Client) Album(ctx context.Context, id int) (*Album, error) {
	var out Album
	if err := c.do(ctx, http.MethodGet, "/album/"+strconv.Itoa(id), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// LookupAlbum finds a MusicBrainz release group through Lidarr's metadata
// server; ErrNotFound when it does not know it.
func (c *Client) LookupAlbum(ctx context.Context, mbid string) (*Album, error) {
	var raws []map[string]any
	if err := c.do(ctx, http.MethodGet, "/album/lookup", url.Values{"term": {"lidarr:" + mbid}}, nil, &raws); err != nil {
		return nil, err
	}
	for _, raw := range raws {
		if id, _ := raw["foreignAlbumId"].(string); strings.EqualFold(id, mbid) {
			b, _ := json.Marshal(raw)
			var a Album
			if err := json.Unmarshal(b, &a); err != nil {
				return nil, err
			}
			a.raw = raw
			return &a, nil
		}
	}
	return nil, ErrNotFound
}

// AddOptions say where a new album's artist goes.
type AddOptions struct {
	RootFolderPath    string
	QualityProfileID  int
	MetadataProfileID int
}

// AddAlbum adds a looked-up album, monitored and searched for. Its artist is
// added too when Lidarr does not have it, with none of the artist's other
// albums monitored.
func (c *Client) AddAlbum(ctx context.Context, looked *Album, opts AddOptions) (*Album, error) {
	if looked == nil || looked.raw == nil {
		return nil, errors.New("album was not looked up")
	}
	body := map[string]any{}
	for k, v := range looked.raw {
		body[k] = v
	}
	body["monitored"] = true
	body["anyReleaseOk"] = true
	body["addOptions"] = map[string]any{"searchForNewAlbum": true}
	artist, _ := body["artist"].(map[string]any)
	if artist == nil {
		return nil, errors.New("lidarr's lookup named no artist for the album")
	}
	a := map[string]any{}
	for k, v := range artist {
		a[k] = v
	}
	a["qualityProfileId"] = opts.QualityProfileID
	a["metadataProfileId"] = opts.MetadataProfileID
	a["rootFolderPath"] = opts.RootFolderPath
	a["monitored"] = true
	a["monitorNewItems"] = "none"
	a["addOptions"] = map[string]any{"monitor": "none", "searchForMissingAlbums": false}
	body["artist"] = a
	var out Album
	if err := c.do(ctx, http.MethodPost, "/album", nil, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MonitorAlbum switches an album's monitoring on.
func (c *Client) MonitorAlbum(ctx context.Context, id int) error {
	return c.do(ctx, http.MethodPut, "/album/monitor", nil, map[string]any{"albumIds": []int{id}, "monitored": true}, nil)
}

// MonitorArtist switches an artist's monitoring on and leaves the rest of the
// artist as it is: which albums it monitors, and how it treats new releases.
// Lidarr grabs releases from RSS only for a monitored artist.
func (c *Client) MonitorArtist(ctx context.Context, id int) error {
	var artist map[string]any
	if err := c.do(ctx, http.MethodGet, "/artist/"+strconv.Itoa(id), nil, nil, &artist); err != nil {
		return err
	}
	if monitored, _ := artist["monitored"].(bool); monitored {
		return nil
	}
	artist["monitored"] = true
	return c.do(ctx, http.MethodPut, "/artist/"+strconv.Itoa(id), nil, artist, nil)
}

// SearchAlbum starts Lidarr's search for an album.
func (c *Client) SearchAlbum(ctx context.Context, id int) error {
	return c.do(ctx, http.MethodPost, "/command", nil, map[string]any{"name": "AlbumSearch", "albumIds": []int{id}}, nil)
}

// QueueItem is one download in Lidarr's queue.
type QueueItem struct {
	AlbumID                 int        `json:"albumId"`
	Size                    float64    `json:"size"`
	SizeLeft                float64    `json:"sizeleft"`
	Status                  string     `json:"status"`
	TrackedDownloadStatus   string     `json:"trackedDownloadStatus"`
	TrackedDownloadState    string     `json:"trackedDownloadState"`
	EstimatedCompletionTime *time.Time `json:"estimatedCompletionTime,omitempty"`
}

// Queue lists the downloads for an album.
func (c *Client) Queue(ctx context.Context, albumID int) ([]QueueItem, error) {
	var out []QueueItem
	err := c.do(ctx, http.MethodGet, "/queue/details", url.Values{"albumIds": {strconv.Itoa(albumID)}}, nil, &out)
	return out, err
}
