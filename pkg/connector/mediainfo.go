// mautrix-groupme - A Matrix-GroupMe puppeting bridge.
// Copyright (C) 2026 The mautrix-groupme contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"bytes"
	"encoding/json"
	"math"
	"mime"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/groupme-lib"
	"github.com/beeper/groupme/pkg/groupmeext"
)

// GroupMe image URLs name the file after its dimensions and format, e.g.
// i.groupme.com/498x273.gif.<hash> or m.groupme.com/uploads/<id>/200x154.original.gif.
var imageNamePattern = regexp.MustCompile(`^(\d+)x(\d+)\.(?:original\.)?([A-Za-z0-9]+)`)

func imageInfoFromURL(rawURL string) *event.FileInfo {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	match := imageNamePattern.FindStringSubmatch(path.Base(parsed.Path))
	if match == nil {
		if groupmeext.IsGiphyImageURL(rawURL) {
			return &event.FileInfo{MimeType: "image/gif"}
		}
		return nil
	}
	info := &event.FileInfo{MimeType: mime.TypeByExtension("." + strings.ToLower(match[3]))}
	info.Width, _ = strconv.Atoi(match[1])
	info.Height, _ = strconv.Atoi(match[2])
	return info
}

func sameMediaURL(a, b string) bool {
	if a == "" || b == "" {
		return false
	} else if a == b {
		return true
	}
	pa, errA := url.Parse(a)
	pb, errB := url.Parse(b)
	return errA == nil && errB == nil && pa.Host != "" && strings.EqualFold(pa.Host, pb.Host) && pa.Path == pb.Path
}

// GroupMe appends media URLs and document notices to the text for older
// clients; its own clients hide them when the attachment is shown.
func visibleText(log *zerolog.Logger, msg *groupme.Message, hideFileNotice bool) string {
	text := msg.Text
	for {
		trimmed := strings.TrimRightFunc(text, unicode.IsSpace)
		cut := strings.LastIndexAny(trimmed, " \t\n") + 1
		if !slices.ContainsFunc(msg.Attachments, func(att *groupme.Attachment) bool {
			return att != nil && (att.Type == groupme.Image || att.Type == groupme.Video) && sameMediaURL(trimmed[cut:], att.URL)
		}) {
			break
		}
		text = strings.TrimRightFunc(trimmed[:cut], unicode.IsSpace)
	}
	if hideFileNotice && slices.ContainsFunc(msg.Attachments, func(att *groupme.Attachment) bool {
		return att != nil && att.Type == groupme.File
	}) {
		if strings.HasPrefix(text, "Shared a document:") {
			return ""
		}
		if before, _, ok := strings.Cut(text, " - Shared a document:"); ok {
			text = strings.TrimRightFunc(before, unicode.IsSpace)
		}
	}
	if strings.HasPrefix(text, "⚠️You received a voice note") && slices.ContainsFunc(msg.Attachments, func(att *groupme.Attachment) bool {
		return att != nil && att.Type == groupme.Audio
	}) {
		return ""
	}
	trimmed := strings.TrimSpace(text)
	sticker := groupmeext.IsStickerURL(trimmed)
	if (sticker || groupmeext.IsGiphyImageURL(trimmed)) && slices.ContainsFunc(msg.Attachments, func(att *groupme.Attachment) bool {
		return att != nil && (att.Type == "linked_image" || att.Type == "postprocessing" || (sticker && att.Type == groupme.Image))
	}) {
		return ""
	}
	if link := calendarEventLink(log, msg); link != "" && !strings.Contains(text, link) {
		if text = strings.TrimRightFunc(text, unicode.IsSpace); text != "" {
			text += "\n"
		}
		text += link
	}
	return text
}

func calendarEventLink(log *zerolog.Logger, msg *groupme.Message) string {
	if msg.Event == nil || msg.Event.Type != "calendar.event.created" {
		return ""
	}
	var data struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(msg.Event.Data, &data); err != nil {
		log.Warn().Str("event_type", msg.Event.Type).Strs("event_data_shape", shape.JSON(msg.Event.Data, 3)).Msg("Failed to parse GroupMe calendar event data")
		return ""
	}
	if data.URL == "" {
		log.Debug().Str("event_type", msg.Event.Type).Strs("event_data_shape", shape.JSON(msg.Event.Data, 3)).Msg("GroupMe calendar event missing URL")
		return ""
	}
	if !strings.HasPrefix(data.URL, "https://") {
		log.Warn().Str("event_type", msg.Event.Type).Strs("event_data_shape", shape.JSON(msg.Event.Data, 3)).Msg("Ignoring GroupMe calendar event link with unexpected URL")
		return ""
	}
	return data.URL
}

func albumAttachments(log *zerolog.Logger, msg *groupme.Message) []*groupme.Attachment {
	if msg.Event == nil || msg.Event.Type != "gallery.album.add.media" {
		return nil
	}
	var data struct {
		Album struct {
			MediaTypes []string `json:"media_types"`
			MediaURLs  []string `json:"media_urls"`
		} `json:"album"`
	}
	if err := json.Unmarshal(msg.Event.Data, &data); err != nil || len(data.Album.MediaURLs) == 0 {
		log.Warn().Bool("decode_error", err != nil).Str("event_type", msg.Event.Type).Strs("event_data_shape", shape.JSON(msg.Event.Data, 3)).Msg("Failed to parse GroupMe album event data")
		return nil
	}
	var atts []*groupme.Attachment
	for i, mediaURL := range data.Album.MediaURLs {
		if mediaURL == "" {
			continue
		}
		attType := groupme.Image
		if i < len(data.Album.MediaTypes) {
			switch data.Album.MediaTypes[i] {
			case "video":
				attType = groupme.Video
			case "", "image":
			default:
				log.Debug().Str("media_type", data.Album.MediaTypes[i]).Msg("Unknown GroupMe album media type")
			}
		}
		atts = append(atts, &groupme.Attachment{Type: attType, URL: mediaURL})
	}
	return atts
}

// Matrix voice waveforms range from 0 to 1024; GroupMe peaks from 0 to 1.
const waveformScale = 1024

func addVoiceNoteInfo(content *event.MessageEventContent, att *groupme.Attachment) bool {
	if content.Info == nil {
		content.Info = &event.FileInfo{}
	}
	content.Info.Duration = int(att.Duration * 1000)
	content.MSC3245Voice = &event.MSC3245Voice{}
	content.MSC1767Audio = &event.MSC1767Audio{Duration: content.Info.Duration}
	peaks, ok := parsePeaks(att.Peaks)
	for _, peak := range peaks {
		content.MSC1767Audio.Waveform = append(content.MSC1767Audio.Waveform, int(math.Round(min(max(peak, 0), 1)*waveformScale)))
	}
	return ok
}

func parsePeaks(raw json.RawMessage) ([]float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	var encoded string
	if json.Unmarshal(trimmed, &encoded) == nil {
		// Live DM events send comma-separated peaks without array brackets.
		encoded = strings.TrimSpace(encoded)
		if encoded == "" {
			return nil, true
		}
		if !strings.HasPrefix(encoded, "[") {
			encoded = "[" + encoded + "]"
		}
		trimmed = []byte(encoded)
	}
	var peaks []float64
	err := json.Unmarshal(trimmed, &peaks)
	return peaks, err == nil
}

func voiceNoteAttachment(content *event.MessageEventContent, uploaded *groupmeext.UploadedMedia) *groupme.Attachment {
	att := &groupme.Attachment{Type: groupme.Audio, URL: uploaded.RenderURL, TranscriptURL: uploaded.TranscriptURL}
	durationMS := 0
	if content.MSC1767Audio != nil {
		durationMS = content.MSC1767Audio.Duration
		if len(content.MSC1767Audio.Waveform) > 0 {
			peaks := make([]float64, len(content.MSC1767Audio.Waveform))
			for i, sample := range content.MSC1767Audio.Waveform {
				peaks[i] = min(max(float64(sample)/waveformScale, 0), 1)
			}
			encoded, _ := json.Marshal(peaks)
			att.Peaks, _ = json.Marshal(string(encoded))
		}
	}
	if durationMS == 0 && content.Info != nil {
		durationMS = content.Info.Duration
	}
	// GroupMe's clients send whole seconds.
	if durationMS > 0 {
		att.Duration = max(1, math.Round(float64(durationMS)/1000))
	}
	return att
}
