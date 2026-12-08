package connector

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"unicode/utf8"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/beeper/groupme-lib"
)

var (
	_ bridgev2.RoomNameHandlingNetworkAPI   = (*GMClient)(nil)
	_ bridgev2.RoomTopicHandlingNetworkAPI  = (*GMClient)(nil)
	_ bridgev2.RoomAvatarHandlingNetworkAPI = (*GMClient)(nil)
)

const (
	maxGroupNameLength        = 140
	maxGroupDescriptionLength = 255
)

func (gc *GMClient) HandleMatrixRoomName(ctx context.Context, msg *bridgev2.MatrixRoomName) (bool, error) {
	if msg.Content.Name == "" {
		return false, permanentFailure(event.MessageStatusUnsupported, "GroupMe groups must have a name")
	} else if utf8.RuneCountInString(msg.Content.Name) > maxGroupNameLength {
		return false, permanentFailure(event.MessageStatusUnsupported, "GroupMe group names are limited to %d characters", maxGroupNameLength)
	}
	if _, err := gc.updateGroup(ctx, msg.Portal, groupme.GroupUpdate{Name: &msg.Content.Name}); err != nil {
		return false, err
	}
	msg.Portal.Name = msg.Content.Name
	msg.Portal.NameSet = true
	return true, nil
}

func (gc *GMClient) HandleMatrixRoomTopic(ctx context.Context, msg *bridgev2.MatrixRoomTopic) (bool, error) {
	if utf8.RuneCountInString(msg.Content.Topic) > maxGroupDescriptionLength {
		return false, permanentFailure(event.MessageStatusUnsupported, "GroupMe group descriptions are limited to %d characters", maxGroupDescriptionLength)
	}
	if _, err := gc.updateGroup(ctx, msg.Portal, groupme.GroupUpdate{Description: &msg.Content.Topic}); err != nil {
		return false, err
	}
	msg.Portal.Topic = msg.Content.Topic
	msg.Portal.TopicSet = true
	return true, nil
}

func (gc *GMClient) HandleMatrixRoomAvatar(ctx context.Context, msg *bridgev2.MatrixRoomAvatar) (bool, error) {
	if msg.Content.URL == "" {
		return false, permanentFailure(event.MessageStatusUnsupported, "GroupMe doesn't support removing a group picture")
	}
	imageURL, data, err := gc.uploadGroupAvatar(ctx, msg.Content.URL)
	if err != nil {
		return false, err
	}
	group, err := gc.updateGroup(ctx, msg.Portal, groupme.GroupUpdate{ImageURL: &imageURL})
	if err != nil {
		return false, err
	}
	msg.Portal.AvatarID = networkid.AvatarID(group.ImageURL)
	msg.Portal.AvatarMXC = msg.Content.URL
	msg.Portal.AvatarHash = sha256.Sum256(data)
	msg.Portal.AvatarSet = true
	return true, nil
}

func (gc *GMClient) updateGroup(ctx context.Context, portal *bridgev2.Portal, update groupme.GroupUpdate) (*groupme.Group, error) {
	portalType, groupID := ParsePortalID(portal.ID)
	if portalType != PortalTypeGroup {
		return nil, permanentFailure(event.MessageStatusUnsupported, "GroupMe direct chats don't have a name, description or picture")
	} else if gc.subgroupParent(portal, groupID) != "" {
		return nil, permanentFailure(event.MessageStatusUnsupported, "change the name, description and picture from the main GroupMe group, not a topic")
	}
	group, err := gc.Client.UpdateGroup(ctx, groupID, update)
	if err != nil {
		return nil, gc.membershipError(ctx, err, "change this group's settings")
	} else if group == nil || group.ID != groupID {
		return nil, fmt.Errorf("GroupMe returned invalid group metadata")
	}
	return group, nil
}

func (gc *GMClient) uploadGroupAvatar(ctx context.Context, mxc id.ContentURIString) (string, []byte, error) {
	data, err := gc.Main.br.Bot.DownloadMedia(ctx, mxc, nil)
	if err != nil {
		return "", nil, fmt.Errorf("%w from Matrix: %w", bridgev2.ErrMediaDownloadFailed, err)
	}
	mimeType := http.DetectContentType(data)
	if _, ok := imageMimes[mimeType]; !ok {
		return "", nil, permanentFailure(event.MessageStatusUnsupported, "GroupMe group pictures must be JPEG, PNG or GIF")
	}
	imageURL, err := gc.Client.UploadImage(ctx, data, mimeType)
	if err != nil {
		return "", nil, gc.wrapGroupMeError(err, "failed to upload group picture")
	}
	return imageURL, data, nil
}
