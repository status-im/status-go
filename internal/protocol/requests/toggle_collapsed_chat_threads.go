package requests

import "errors"

var ErrToggleCollapsedChatThreadsInvalidChatID = errors.New("toggle-collapsed-chat-threads: invalid chat id")

type ToggleCollapsedChatThreads struct {
	ChatID    string `json:"chatId"`
	Collapsed bool   `json:"collapsed"`
}

func (r *ToggleCollapsedChatThreads) Validate() error {
	if r == nil || len(r.ChatID) == 0 {
		return ErrToggleCollapsedChatThreadsInvalidChatID
	}

	return nil
}
