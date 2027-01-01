package groupmeext

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"

	"github.com/beeper/groupme-lib"
)

// DownloadImage fetches an unauthenticated image, avatar, or sticker.
func DownloadImage(ctx context.Context, imageURL string) ([]byte, string, error) {
	return downloadMediaURL(ctx, imageURL, "")
}

// DownloadVideo uses the native token-cookie authentication contract, which
// voice notes share.
func DownloadVideo(ctx context.Context, videoURL, token string) ([]byte, string, error) {
	return downloadMediaURL(ctx, videoURL, token)
}

func OpenImage(ctx context.Context, imageURL string) (*MediaStream, error) {
	return streamMediaURL(ctx, imageURL, "")
}

func OpenVideo(ctx context.Context, videoURL, token string) (*MediaStream, error) {
	return streamMediaURL(ctx, videoURL, token)
}

type MediaStream struct {
	io.ReadCloser
	MimeType string
	Size     int64
}

func streamMediaURL(ctx context.Context, mediaURL, token string) (*MediaStream, error) {
	resp, err := openMediaURL(ctx, mediaURL, token, true)
	if err != nil {
		return nil, err
	}
	stream := &MediaStream{ReadCloser: resp.Body, MimeType: resp.Header.Get("Content-Type"), Size: max(resp.ContentLength, 0)}
	if stream.MimeType == "" {
		buf := bufio.NewReader(resp.Body)
		head, _ := buf.Peek(512)
		stream.MimeType = http.DetectContentType(head)
		stream.ReadCloser = struct {
			io.Reader
			io.Closer
		}{buf, resp.Body}
	}
	return stream, nil
}

func openMediaURL(ctx context.Context, mediaURL, token string, stream bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, NormalizeMediaURL(mediaURL), nil)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Str("url_shape", shape.URL(mediaURL)).Msg("Invalid GroupMe media URL")
		return nil, fmt.Errorf("invalid GroupMe media URL")
	}
	if token != "" {
		req.AddCookie(&http.Cookie{Name: "token", Value: token})
		if stream {
			return requestMedia(req, mediaStreamHTTPClient, validateMediaURL)
		}
		return mediaRequest(req)
	}
	if stream {
		return requestMedia(req, imageStreamHTTPClient, validateImageURL)
	}
	return requestMedia(req, imageHTTPClient, validateImageURL)
}

func downloadMediaURL(ctx context.Context, mediaURL, token string) ([]byte, string, error) {
	resp, err := openMediaURL(ctx, mediaURL, token, false)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	data, err := readMedia(resp)
	if err != nil {
		return nil, "", err
	}
	mime := resp.Header.Get("Content-Type")
	if mime == "" {
		mime = http.DetectContentType(data)
	}
	return data, mime, nil
}

// FileMetadata describes a file without downloading its bytes.
type FileMetadata struct {
	FileName string `json:"file_name"`
	FileSize int    `json:"file_size"`
	Mime     string `json:"mime_type"`
}

// DownloadFile resolves a file's metadata, then fetches its bytes. groupID is
// the group ID, or the conversation ID for DMs. Both
// native endpoints use X-Access-Token authentication.
func DownloadFile(ctx context.Context, groupID groupme.ID, fileID, token string) (data []byte, filename, mime string, err error) {
	meta, err := GetFileMetadata(ctx, groupID, fileID, token)
	if err != nil {
		return nil, "", "", err
	}
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("https://file.groupme.com/v1/%s/files/%s", url.PathEscape(string(groupID)), url.PathEscape(fileID)), nil)
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to build file download request")
	}
	dlReq.Header.Set("X-Access-Token", token)

	dlResp, err := mediaRequest(dlReq)
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to download file: %w", err)
	}
	defer dlResp.Body.Close()

	data, err = readMedia(dlResp)
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to read downloaded file: %w", err)
	}
	return data, meta.FileName, meta.Mime, nil
}

func GetFileMetadata(ctx context.Context, groupID groupme.ID, fileID, token string) (*FileMetadata, error) {
	reqBody, err := json.Marshal(struct {
		FileIDs []string `json:"file_ids"`
	}{FileIDs: []string{fileID}})
	if err != nil {
		return nil, fmt.Errorf("failed to build file metadata request body: %w", err)
	}

	metaReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("https://file.groupme.com/v1/%s/fileData", url.PathEscape(string(groupID))), bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("failed to build file metadata request")
	}
	metaReq.Header.Set("X-Access-Token", token)
	metaReq.Header.Set("Content-Type", "application/json")

	metaResp, err := mediaRequest(metaReq)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch file metadata: %w", err)
	}
	defer metaResp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(metaResp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("failed to decode file metadata: %w", err)
	}
	var meta []struct {
		Meta     int          `json:"meta"`
		FileData FileMetadata `json:"file_data"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Strs("response_shape", shape.JSON(raw, 4)).Msg("Failed to decode GroupMe file metadata")
		return nil, fmt.Errorf("failed to decode file metadata: %w", err)
	}
	switch {
	case len(meta) != 1:
		zerolog.Ctx(ctx).Warn().Int("entry_count", len(meta)).Strs("response_shape", shape.JSON(raw, 4)).Msg("Unexpected GroupMe file metadata response")
		return nil, fmt.Errorf("GroupMe returned invalid file metadata: %d entries", len(meta))
	case meta[0].Meta != 0 && (meta[0].Meta < 200 || meta[0].Meta >= 300):
		return nil, &HTTPError{Request: "GroupMe file metadata", StatusCode: meta[0].Meta}
	case meta[0].FileData.FileName == "":
		zerolog.Ctx(ctx).Warn().Strs("response_shape", shape.JSON(raw, 4)).Msg("Unexpected GroupMe file metadata response")
		return nil, fmt.Errorf("GroupMe returned invalid file metadata: empty file name (size %d, mime type set %t)", meta[0].FileData.FileSize, meta[0].FileData.Mime != "")
	case meta[0].FileData.FileSize < 0 || meta[0].FileData.FileSize > MaxMediaSize:
		zerolog.Ctx(ctx).Warn().Int("file_size", meta[0].FileData.FileSize).Strs("response_shape", shape.JSON(raw, 4)).Msg("Unexpected GroupMe file metadata response")
		return nil, fmt.Errorf("GroupMe returned invalid file metadata: size %d outside 0-%d", meta[0].FileData.FileSize, MaxMediaSize)
	}
	return &meta[0].FileData, nil
}

// Upload sessions require a group ID or recipient ID, plus size and extension.
// GroupMe's clients also send the dimensions of videos.
type UploadRequest struct {
	FileSize    int64  `json:"FileSize"`
	SenderId    string `json:"SenderId"`
	Extension   string `json:"Extension"`
	GroupId     string `json:"groupId,omitempty"`
	RecipientId string `json:"recipientId,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
}

// UploadURL is a temporary signed upload destination. The other URLs are
// attachment URLs; no expiry parameter was observed in them.
type UploadedMedia struct {
	UploadURL     string `json:"uploadUrl"`
	RenderURL     string `json:"renderUrl"`
	ThumbnailURL  string `json:"thumbnailUrl"`
	TranscriptURL string `json:"transcriptUrl"`
}

// UploadMedia uploads a video or voice note: it creates a session, then PUTs
// bytes to its signed URL without GroupMe credentials.
func UploadMedia(ctx context.Context, token string, req UploadRequest, data []byte, mimeType string) (*UploadedMedia, error) {
	req.FileSize = int64(len(data))
	reqBody, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to build upload session request: %w", err)
	}

	sessionReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://m.groupme.com/uploads", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("failed to build upload session request: %w", err)
	}
	sessionReq.Header.Set("X-Access-Token", token)
	sessionReq.Header.Set("Content-Type", "application/json")

	sessionResp, err := mediaRequest(sessionReq)
	if err != nil {
		return nil, fmt.Errorf("failed to create upload session: %w", err)
	}
	defer sessionResp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(sessionResp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("failed to decode upload session response: %w", err)
	}
	var session UploadedMedia
	if err := json.Unmarshal(raw, &session); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Strs("response_shape", shape.JSON(raw, 3)).Msg("Failed to decode GroupMe media upload session response")
		return nil, fmt.Errorf("failed to decode upload session response: %w", err)
	}
	if session.UploadURL == "" || session.RenderURL == "" {
		zerolog.Ctx(ctx).Warn().Strs("response_shape", shape.JSON(raw, 3)).Msg("Unexpected GroupMe media upload session response")
		return nil, fmt.Errorf("GroupMe did not return an upload URL for the media session")
	}

	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, session.UploadURL, bytes.NewReader(data))
	if err != nil {
		zerolog.Ctx(ctx).Warn().Str("url_shape", shape.URL(session.UploadURL)).Msg("Invalid GroupMe media upload URL")
		return nil, fmt.Errorf("invalid GroupMe media upload URL")
	}
	putReq.Header.Set("Content-Type", mimeType)
	// Required by Azure Blob Storage for a PUT that creates a new blob
	// (confirmed live: omitting this, or a plain PUT with only
	// X-Access-Token and no SAS URL at all, both fail).
	putReq.Header.Set("x-ms-blob-type", "BlockBlob")

	putResp, err := mediaRequest(putReq)
	if err != nil {
		var urlErr *MediaURLError
		if errors.As(err, &urlErr) {
			zerolog.Ctx(ctx).Warn().Err(err).Str("url_shape", shape.URL(session.UploadURL)).Msg("Rejected GroupMe media upload URL")
		}
		return nil, fmt.Errorf("failed to upload media bytes: %w", err)
	}
	defer putResp.Body.Close()

	return &session, nil
}

// createFileResponse is file.groupme.com's response to starting a file
// upload (see UploadFile): the upload is processed asynchronously, so
// this just points to where to poll for completion.
type createFileResponse struct {
	StatusURL string `json:"status_url"`
}

// fileUploadStatus is the response shape of the status_url a file upload
// returns (see UploadFile). Status is "completed" once FileID is ready to
// use; other values (e.g. some in-progress state) weren't observed live
// since a small test file completed within the first poll every time this
// was tried, so the exact set of possible Status values beyond
// "completed" is unconfirmed.
type fileUploadStatus struct {
	Status string `json:"status"`
	FileID string `json:"file_id"`
}

// UploadFile uploads an outgoing file (GroupMe's file-sharing
// feature -- see DownloadFile's doc comment) and returns its file_id, for
// use as a "file" attachment's file_id. Reverse-engineered live the same
// way as UploadMedia.
//
// Unlike video, this doesn't need a separate SAS-signed upload step --
// file.groupme.com is GroupMe's own file-service (confirmed via its
// response headers, e.g. "x-gm-service: file-service"), not a direct
// Azure Blob Storage passthrough, so a plain X-Access-Token-authenticated
// POST of the raw bytes is enough on its own.
//
// filename is passed as a "name" query parameter -- confirmed live to be
// the *only* thing that makes DownloadFile's metadata lookup come back
// populated afterward: neither a multipart form body (with a proper
// Content-Disposition filename -- the content didn't even transfer that
// way, this endpoint appears to not parse multipart at all), nor the
// Content-Type header, nor several other header/query-param names tried,
// had any effect. mime_type is then derived by GroupMe itself from
// filename's extension (confirmed live: a ".pdf" name produced
// "application/pdf" with no mime type passed anywhere else) -- so the
// mimeType parameter here is honored only as this function's own
// Content-Type request header (harmless either way, but not what
// actually determines the stored mime_type); pass a real filename with
// its real extension to get useful metadata out the other end.
func UploadFile(ctx context.Context, groupID groupme.ID, token, filename string, data []byte, mimeType string) (fileID string, err error) {
	uploadURL := fmt.Sprintf("https://file.groupme.com/v1/%s/files", url.PathEscape(string(groupID)))
	if filename != "" {
		uploadURL += "?name=" + url.QueryEscape(url.QueryEscape(filename))
	}
	createReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("failed to build file upload request: %w", err)
	}
	createReq.Header.Set("X-Access-Token", token)
	if mimeType != "" {
		createReq.Header.Set("Content-Type", mimeType)
	}

	createResp, err := mediaRequest(createReq)
	if err != nil {
		return "", fmt.Errorf("failed to start file upload: %w", err)
	}
	defer createResp.Body.Close()

	createRaw, err := io.ReadAll(io.LimitReader(createResp.Body, 1024*1024))
	if err != nil {
		return "", fmt.Errorf("failed to decode file upload response: %w", err)
	}
	var created createFileResponse
	if err := json.Unmarshal(createRaw, &created); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Strs("response_shape", shape.JSON(createRaw, 3)).Msg("Failed to decode GroupMe file upload response")
		return "", fmt.Errorf("failed to decode file upload response: %w", err)
	}
	if created.StatusURL == "" {
		zerolog.Ctx(ctx).Warn().Strs("response_shape", shape.JSON(createRaw, 3)).Msg("Unexpected GroupMe file upload response")
		return "", fmt.Errorf("GroupMe did not return a status URL for the file upload")
	}

	// The upload is processed asynchronously; poll until it reports
	// completed. Every real upload tried during development (all well
	// under 1MB) completed by the very first poll, but this retries with
	// a short fixed delay for a while regardless, in case a larger real
	// file takes longer -- unconfirmed live, since only small test files
	// were ever tried (see this function's doc comment).
	const pollInterval = 500 * time.Millisecond
	const maxAttempts = 20 // ~10s total
	var lastStatus string
	var lastStatusRaw []byte
	for attempt := 0; attempt < maxAttempts; attempt++ {
		statusReq, err := http.NewRequestWithContext(ctx, http.MethodGet, created.StatusURL, nil)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Str("url_shape", shape.URL(created.StatusURL)).Msg("Invalid GroupMe file status URL")
			return "", fmt.Errorf("invalid GroupMe file status URL")
		}
		if statusReq.URL.Host != "file.groupme.com" {
			zerolog.Ctx(ctx).Warn().Str("url_shape", shape.URL(created.StatusURL)).Msg("Unexpected GroupMe file status host")
			return "", fmt.Errorf("invalid GroupMe file status host")
		}
		statusReq.Header.Set("X-Access-Token", token)

		statusResp, err := mediaRequest(statusReq)
		if err != nil {
			return "", fmt.Errorf("failed to check file upload status: %w", err)
		}
		statusRaw, readErr := io.ReadAll(io.LimitReader(statusResp.Body, 1024*1024))
		statusResp.Body.Close()
		if readErr != nil {
			return "", fmt.Errorf("failed to decode file upload status: %w", readErr)
		}
		var status fileUploadStatus
		if decodeErr := json.Unmarshal(statusRaw, &status); decodeErr != nil {
			zerolog.Ctx(ctx).Warn().Err(decodeErr).Strs("response_shape", shape.JSON(statusRaw, 3)).Msg("Failed to decode GroupMe file upload status")
			return "", fmt.Errorf("failed to decode file upload status: %w", decodeErr)
		}
		lastStatus = status.Status
		lastStatusRaw = statusRaw

		if status.Status == "completed" {
			if status.FileID == "" {
				zerolog.Ctx(ctx).Warn().Strs("response_shape", shape.JSON(statusRaw, 3)).Msg("GroupMe completed file upload without a file ID")
				return "", fmt.Errorf("GroupMe completed file upload without a file ID")
			}
			return status.FileID, nil
		}
		if status.Status == "failed" || status.Status == "error" {
			zerolog.Ctx(ctx).Warn().Str("status", status.Status).Strs("response_shape", shape.JSON(statusRaw, 3)).Msg("GroupMe failed to process uploaded file")
			return "", fmt.Errorf("GroupMe could not process the uploaded file")
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollInterval):
		}
	}

	zerolog.Ctx(ctx).Warn().Str("status", lastStatus).Strs("response_shape", shape.JSON(lastStatusRaw, 3)).Msg("Timed out waiting for GroupMe file upload status")
	return "", fmt.Errorf("timed out waiting for GroupMe to finish processing the uploaded file")
}
