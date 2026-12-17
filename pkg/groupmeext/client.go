package groupmeext

import (
	"context"
	"net/http"

	"github.com/beeper/groupme-lib"
)

type Client struct {
	*groupme.Client
}

// NewClient creates a new GroupMe API Client
func NewClient(authToken string) *Client {
	n := Client{
		Client: groupme.NewClient(authToken),
	}
	return &n
}

// NewClientWithHTTPClient creates a GroupMe API Client that sends its
// requests through httpClient.
func NewClientWithHTTPClient(authToken string, httpClient *http.Client) *Client {
	return &Client{Client: groupme.NewClientWithHTTPClient(authToken, httpClient)}
}

func (c Client) IndexAllGroups(ctx context.Context) ([]*groupme.Group, error) {
	var groups []*groupme.Group
	for page := 1; ; page++ {
		batch, err := c.IndexGroups(ctx, &groupme.GroupsQuery{Page: page, PerPage: 100})
		if err != nil {
			return nil, err
		}
		groups = append(groups, batch...)
		if len(batch) < 100 {
			return groups, nil
		}
	}
}

func (c Client) IndexAllChats(ctx context.Context) ([]*groupme.Chat, error) {
	var chats []*groupme.Chat
	for page := 1; ; page++ {
		batch, err := c.IndexChats(ctx, &groupme.IndexChatsQuery{Page: page, PerPage: 100})
		if err != nil {
			return nil, err
		}
		chats = append(chats, batch...)
		if len(batch) < 100 {
			return chats, nil
		}
	}
}
