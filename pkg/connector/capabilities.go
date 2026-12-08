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
	"context"
	"time"

	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"

	"github.com/beeper/groupme/pkg/groupmeext"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

var generalCaps = &bridgev2.NetworkGeneralCapabilities{
	DisappearingMessages: false,
	AggressiveUpdateInfo: false,
	Provisioning: bridgev2.ProvisioningCapabilities{
		ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{CreateDM: true, ContactList: true},
		GroupCreation: map[string]bridgev2.GroupTypeCapabilities{
			"group": {
				TypeDescription: "a group chat",

				Name:         bridgev2.GroupFieldCapability{Allowed: true, Required: true, MaxLength: maxGroupNameLength},
				Avatar:       bridgev2.GroupFieldCapability{Allowed: true},
				Topic:        bridgev2.GroupFieldCapability{Allowed: true, MaxLength: maxGroupDescriptionLength},
				Participants: bridgev2.GroupFieldCapability{Allowed: true},
			},
		},
		ImagePackImport: true,
	},
}

func (gc *GMConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return generalCaps
}

const MaxFileSize = 25 * 1024 * 1024
const MaxDocumentSize = groupmeext.MaxMediaSize

var imageMimes = map[string]event.CapabilitySupportLevel{
	"image/png":  event.CapLevelFullySupported,
	"image/jpeg": event.CapLevelFullySupported,
	"image/gif":  event.CapLevelFullySupported,
}

var stickerMimes = map[string]event.CapabilitySupportLevel{
	"image/png":  event.CapLevelFullySupported,
	"image/jpeg": event.CapLevelFullySupported,
	"image/gif":  event.CapLevelFullySupported,
	"image/webp": event.CapLevelFullySupported,
}

var gifMimes = map[string]event.CapabilitySupportLevel{
	"image/gif": event.CapLevelFullySupported,
}

var videoMimes = map[string]event.CapabilitySupportLevel{
	"video/mp4": event.CapLevelFullySupported,
}

// Beeper clients transcode voice recordings to a listed type before sending.
var voiceMimes = map[string]event.CapabilitySupportLevel{
	"audio/mp4": event.CapLevelFullySupported,
}

var fileMimes = map[string]event.CapabilitySupportLevel{
	"application/*": event.CapLevelFullySupported,
	"text/*":        event.CapLevelFullySupported,
}

var roomCaps = &event.RoomFeatures{
	ID: "fi.mau.groupme.capabilities.2026_12_08.2",
	Formatting: event.FormattingFeatureMap{
		event.FmtUserLink: event.CapLevelFullySupported,
	},
	File: event.FileFeatureMap{
		event.MsgImage: {
			MimeTypes: imageMimes,
			Caption:   event.CapLevelFullySupported,
			MaxSize:   MaxFileSize,
		},
		event.CapMsgGIF: {
			MimeTypes: gifMimes,
			Caption:   event.CapLevelFullySupported,
			MaxSize:   MaxFileSize,
		},
		event.CapMsgSticker: {
			MimeTypes: stickerMimes,
			MaxSize:   MaxFileSize,
		},
		event.MsgVideo: {
			MimeTypes: videoMimes,
			Caption:   event.CapLevelFullySupported,
			MaxSize:   MaxFileSize,
		},
		event.CapMsgVoice: {
			MimeTypes: voiceMimes,
			Caption:   event.CapLevelDropped,
			MaxSize:   MaxFileSize,
		},
		event.MsgFile: {
			MimeTypes: fileMimes,
			Caption:   event.CapLevelFullySupported,
			MaxSize:   MaxDocumentSize,
		},
	},
	MaxTextLength:       1000,
	Edit:                event.CapLevelPartialSupport,
	Delete:              event.CapLevelFullySupported,
	EditMaxAge:          ptr.Ptr(jsontime.S(15 * time.Minute)),
	TypingNotifications: true,
	Reply:               event.CapLevelFullySupported,
	Reaction:            event.CapLevelFullySupported,
	ReactionCount:       1,
	LocationMessage:     event.CapLevelPartialSupport,
	// Beeper also uses this capability to enable voting on received polls.
	Poll: event.CapLevelPartialSupport,
	MemberActions: event.MemberFeatureMap{
		event.MemberActionInvite: event.CapLevelFullySupported,
		event.MemberActionKick:   event.CapLevelFullySupported,
		event.MemberActionLeave:  event.CapLevelFullySupported,
	},
	State: event.StateFeatureMap{
		event.StateRoomName.Type:   {Level: event.CapLevelFullySupported},
		event.StateRoomAvatar.Type: {Level: event.CapLevelFullySupported},
		event.StateTopic.Type:      {Level: event.CapLevelFullySupported},
	},
}

var subgroupRoomCaps = func() *event.RoomFeatures {
	caps := roomCaps.Clone()
	caps.ID += ".subgroup"
	caps.MemberActions = nil
	caps.State = nil
	return caps
}()

var dmRoomCaps = func() *event.RoomFeatures {
	caps := roomCaps.Clone()
	caps.ID += ".dm"
	delete(caps.File, event.MsgFile)
	caps.Poll = event.CapLevelUnsupported
	caps.MemberActions = nil
	caps.State = nil
	caps.ReadReceipts = true
	caps.DeleteChat = true
	caps.BlockUser = true
	caps.MessageRequest = &event.MessageRequestFeatures{
		AcceptWithMessage: event.CapLevelPartialSupport,
		AcceptWithButton:  event.CapLevelFullySupported,
	}
	return caps
}()

func (gc *GMClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	if portal != nil {
		portalType, gmid := ParsePortalID(portal.ID)
		if portalType == PortalTypeDM {
			return dmRoomCaps
		} else if gc.subgroupParent(portal, gmid) != "" {
			return subgroupRoomCaps
		}
	}
	return roomCaps
}
