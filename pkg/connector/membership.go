package connector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/groupme-lib"
)

var (
	_ bridgev2.MembershipHandlingNetworkAPI = (*GMClient)(nil)
	_ bridgev2.PowerLevelHandlingNetworkAPI = (*GMClient)(nil)
)

const (
	addFailedRegionBlocked    = 428
	addFailedGroupFull        = "40013"
	addFailedTooManyPending   = "40017"
	addMembersResultsAttempts = 5
)

func (gc *GMClient) HandleMatrixMembership(ctx context.Context, msg *bridgev2.MatrixMembershipChange) (_ *bridgev2.MatrixMembershipResult, err error) {
	if msg.Type.IsSelf && msg.OrigSender != nil {
		return nil, nil
	}
	switch msg.Type {
	case bridgev2.Invite, bridgev2.Kick, bridgev2.Leave:
	default:
		return nil, nil
	}
	portalType, groupID := ParsePortalID(msg.Portal.ID)
	if portalType != PortalTypeGroup {
		if msg.Type == bridgev2.Invite {
			return nil, permanentFailure(event.MessageStatusUnsupported, "GroupMe direct chats can't have more members")
		}
		return nil, nil
	} else if gc.subgroupParent(msg.Portal, groupID) != "" {
		return nil, permanentFailure(event.MessageStatusUnsupported, "manage members from the main GroupMe group, not a topic")
	}
	defer func() {
		if err != nil {
			gc.resyncGroup(groupID)
		}
	}()
	userID, name, err := targetUser(msg.Target)
	if err != nil {
		return nil, err
	}
	if msg.Type == bridgev2.Invite {
		return nil, gc.addGroupMember(ctx, groupID, userID, cmp.Or(name, string(userID)))
	}
	return nil, gc.removeGroupMember(ctx, groupID, userID)
}

func targetUser(target bridgev2.GhostOrUserLogin) (groupme.ID, string, error) {
	switch target := target.(type) {
	case *bridgev2.Ghost:
		return ParseUserID(target.ID), target.Name, nil
	case *bridgev2.UserLogin:
		return groupme.ID(target.ID), target.RemoteName, nil
	default:
		return "", "", fmt.Errorf("unknown membership target type %T", target)
	}
}

func (gc *GMClient) HandleMatrixPowerLevels(ctx context.Context, msg *bridgev2.MatrixPowerLevelChange) (changed bool, err error) {
	portalType, groupID := ParsePortalID(msg.Portal.ID)
	if portalType != PortalTypeGroup || gc.subgroupParent(msg.Portal, groupID) != "" {
		return false, nil
	}
	defer func() {
		if err != nil {
			gc.resyncGroup(groupID)
		}
	}()
	errUnsupported := permanentFailure(event.MessageStatusUnsupported, "GroupMe only supports making members admins")
	if msg.UsersDefault != nil || msg.EventsDefault != nil || msg.StateDefault != nil || msg.Invite != nil ||
		msg.Kick != nil || msg.Ban != nil || msg.Redact != nil || len(msg.Events) > 0 {
		return false, errUnsupported
	}
	roles := make(map[groupme.ID]string, len(msg.Users))
	for _, plc := range msg.Users {
		if plc.OrigLevel > adminPL || (plc.NewLevel != memberPL && plc.NewLevel != adminPL) {
			return false, errUnsupported
		} else if (plc.NewLevel < adminPL) == (plc.OrigLevel < adminPL) {
			continue
		}
		userID, _, err := targetUser(plc.Target)
		if err != nil {
			return false, err
		}
		roles[userID] = "user"
		if plc.NewLevel == adminPL {
			roles[userID] = "admin"
		}
	}
	if len(roles) == 0 {
		return false, nil
	}
	group, err := gc.Client.ShowGroup(ctx, groupID)
	if err != nil {
		return false, gc.membershipError(ctx, err, "change admins")
	} else if group == nil {
		return false, fmt.Errorf("GroupMe returned no group metadata")
	}
	for _, member := range group.Members {
		if member == nil || roles[member.UserID] == "" {
			continue
		}
		if _, err = gc.Client.UpdateMemberRole(ctx, groupID, member.ID, roles[member.UserID]); err != nil {
			return false, gc.membershipError(ctx, err, "change admins")
		}
		delete(roles, member.UserID)
	}
	if len(roles) > 0 {
		return false, permanentFailure(event.MessageStatusGenericError, "they aren't in this GroupMe group")
	}
	return true, nil
}

func (gc *GMClient) addGroupMember(ctx context.Context, groupID, userID groupme.ID, name string) error {
	guid := uuid.NewString()
	resultsID, err := gc.Client.AddMembers(ctx, groupID, &groupme.Member{
		UserID:   userID,
		Nickname: name,
		GUID:     guid,
	})
	if err != nil {
		return gc.membershipError(ctx, err, "add "+name)
	}
	for attempt := 1; attempt <= addMembersResultsAttempts; attempt++ {
		select {
		case <-time.After(time.Duration(50*(1<<attempt-1)) * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
		result, err := gc.Client.AddMembersResults(ctx, groupID, resultsID)
		if errors.Is(err, groupme.ErrAddMembersPending) {
			continue
		} else if err != nil {
			return gc.membershipError(ctx, err, "add "+name)
		}
		for _, member := range result.Members {
			if member != nil && member.GUID == guid {
				return nil
			}
		}
		for _, failed := range result.Failed {
			switch {
			case failed == nil || (failed.GUID != "" && failed.GUID != guid):
			case failed.CodeDetailed == addFailedGroupFull:
				return permanentFailure(event.MessageStatusGenericError, "this GroupMe group is full")
			case failed.CodeDetailed == addFailedTooManyPending:
				return permanentFailure(event.MessageStatusGenericError, "this GroupMe group has too many pending invites")
			case failed.Code == addFailedRegionBlocked:
				return permanentFailure(event.MessageStatusUnsupported, "GroupMe doesn't allow adding %s from their region", name)
			case failed.Code == http.StatusUnauthorized:
				return permanentFailure(event.MessageStatusNoPermission, "GroupMe didn't let you add %s, they need to be one of your GroupMe contacts", name)
			default:
				zerolog.Ctx(ctx).Warn().Int("code", failed.Code).Str("code_detailed", string(failed.CodeDetailed)).Msg("Unmapped GroupMe add member failure code")
			}
		}
		return permanentFailure(event.MessageStatusNoPermission, "GroupMe didn't let you add %s", name)
	}
	return bridgev2.WrapErrorInStatus(errors.New("GroupMe didn't confirm the add in time")).
		WithErrorAsMessage().
		WithStatus(event.MessageStatusRetriable).
		WithErrorReason(event.MessageStatusNetworkError)
}

func (gc *GMClient) removeGroupMember(ctx context.Context, groupID, userID groupme.ID) error {
	group, err := gc.Client.ShowGroup(ctx, groupID)
	if err != nil {
		return gc.membershipError(ctx, err, "remove members")
	} else if group == nil {
		return fmt.Errorf("GroupMe returned no group metadata")
	}
	for _, member := range group.Members {
		if member != nil && member.UserID == userID {
			if err = gc.Client.RemoveMember(ctx, groupID, member.ID); err != nil {
				return gc.membershipError(ctx, err, "remove "+cmp.Or(member.Name, member.Nickname, string(userID)))
			}
			return nil
		}
	}
	return nil
}

func (gc *GMClient) membershipError(ctx context.Context, err error, action string) error {
	var meta *groupme.Meta
	if !errors.As(err, &meta) {
		return gc.wrapGroupMeError(err, "couldn't reach GroupMe")
	}
	switch meta.Code {
	case http.StatusUnauthorized, http.StatusForbidden:
		if _, meErr := gc.Client.MyUser(ctx); meErr != nil {
			return gc.wrapGroupMeError(meErr, "couldn't reach GroupMe")
		}
		return permanentFailure(event.MessageStatusNoPermission, "GroupMe doesn't let you %s", action)
	case http.StatusBadRequest:
		if len(meta.Errors) > 0 {
			return permanentFailure(event.MessageStatusGenericError, "GroupMe: %s", strings.Join(meta.Errors, ", "))
		}
	}
	return gc.wrapGroupMeError(err, "couldn't reach GroupMe")
}
