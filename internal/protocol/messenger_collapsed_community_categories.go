package protocol

type CollapsedCommunityCategory struct {
	CommunityID string `json:"communityId"`
	CategoryID  string `json:"categoryId"`
	Collapsed   bool   `json:"collapsed"`
}

func (m *Messenger) CollapsedCommunityCategories() ([]CollapsedCommunityCategory, error) {
	return m.persistence.CollapsedCommunityCategories()
}
