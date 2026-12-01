package protocol

import "github.com/status-im/status-go/internal/protocol/requests"

type CollapsedChatThreads struct {
	ChatID string `json:"chatId"`
}

func (m *Messenger) ToggleCollapsedChatThreads(request *requests.ToggleCollapsedChatThreads) error {
	if err := request.Validate(); err != nil {
		return err
	}

	return m.persistence.UpsertCollapsedChatThreads(request.ChatID, request.Collapsed)
}

func (m *Messenger) CollapsedChatThreads() ([]CollapsedChatThreads, error) {
	return m.persistence.CollapsedChatThreads()
}
