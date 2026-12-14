package protocol

import (
	"context"
	"crypto/ecdsa"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
)

const communityMemberOnlyThreadCreationError = "only community members can create threads in this community"
const threadEditPermissionError = "only the thread creator or an admin can edit this thread"

type MessagePageWithThreadSummaries struct {
	Messages             []*common.Message `json:"messages"`
	Cursor               string            `json:"cursor"`
	Threads              []*Thread         `json:"threads"`
	ThreadSummariesError string            `json:"threadSummariesError,omitempty"`
}

// MessagesWithThreadSummaries includes composer-created thread roots for albums on the page.
// Summary failures must not prevent the message page from loading.
func (m *Messenger) MessagesWithThreadSummaries(chatID, cursor string, limit, participantPreviewLimit int) (*MessagePageWithThreadSummaries, error) {
	messages, nextCursor, err := m.MessageByChatID(chatID, "", cursor, limit)
	if err != nil {
		return nil, err
	}
	page := &MessagePageWithThreadSummaries{
		Messages: messages,
		Cursor:   nextCursor,
		Threads:  []*Thread{},
	}
	if len(messages) == 0 || !m.featureFlags.Threads {
		return page, nil
	}
	parentIDs := make([]string, 0, len(messages))
	pageIDs := make(map[string]struct{}, len(messages))
	seenAlbums := make(map[string]struct{})
	var albumIDs []string
	for _, message := range messages {
		pageIDs[message.ID] = struct{}{}
		if message.HasThread == nil || *message.HasThread {
			parentIDs = append(parentIDs, message.ID)
		}
		if albumID := message.GetImage().GetAlbumId(); albumID != "" {
			if _, seen := seenAlbums[albumID]; !seen {
				seenAlbums[albumID] = struct{}{}
				albumIDs = append(albumIDs, albumID)
			}
		}
	}

	roots, err := m.persistence.visibleThreadRootsByAlbumIDs(chatID, albumIDs)
	if err != nil {
		page.ThreadSummariesError = err.Error()
	}
	// Only the original page contributes to the cursor. Extra roots let the
	// client group sibling images and request the canonical root's reactions.
	for _, root := range roots {
		if _, onPage := pageIDs[root.ID]; onPage {
			continue
		}
		if err := m.prepareMessage(root, m.httpServer); err != nil {
			page.ThreadSummariesError = err.Error()
			continue
		}
		page.Messages = append(page.Messages, root)
		parentIDs = append(parentIDs, root.ID)
	}
	if len(parentIDs) == 0 {
		return page, nil
	}
	threads, err := m.ThreadSummariesByParentMessageIDs(chatID, parentIDs, participantPreviewLimit)
	if err != nil {
		page.ThreadSummariesError = err.Error()
	} else {
		page.Threads = threads
	}
	return page, nil
}

// ChatMessagesPage keeps the root album separate from the paginated replies.
func (m *Messenger) ChatMessagesPage(chatID, threadID, cursor string, limit int) (messages, rootMessages []*common.Message, nextCursor string, err error) {
	messages, nextCursor, err = m.MessageByChatID(chatID, threadID, cursor, limit)
	if err != nil || !m.featureFlags.Threads || threadID == "" || cursor != "" {
		return
	}

	thread, lookupErr := m.ThreadByID(chatID, threadID)
	if lookupErr == nil && !thread.Deleted {
		rootMessages, lookupErr = m.messageWithAlbumByID(chatID, thread.ParentMessageID)
	}
	if lookupErr != nil {
		if !errors.Is(lookupErr, common.ErrRecordNotFound) && !errors.Is(lookupErr, sql.ErrNoRows) {
			m.logger.Warn("Failed to load thread root album", zap.Error(lookupErr))
		}
		rootMessages = nil
	}
	return messages, rootMessages, nextCursor, nil
}

func (m *Messenger) ThreadsByChatID(chatID string) ([]*Thread, error) {
	if !m.featureFlags.Threads {
		return nil, ErrThreadFeatureDisabled
	}
	return m.persistence.ThreadsByChatID(chatID)
}

// ThreadByID returns the requested thread in the given chat.
func (m *Messenger) ThreadByID(chatID, threadID string) (*Thread, error) {
	if !m.featureFlags.Threads {
		return nil, ErrThreadFeatureDisabled
	}
	return m.persistence.ThreadByID(chatID, threadID)
}

// ResolveDirectThreadChatID resolves a shared thread using only local data.
// Bind it to its root message rather than trusting received thread metadata alone.
func (m *Messenger) ResolveDirectThreadChatID(threadID string) (string, error) {
	if !m.featureFlags.Threads {
		return "", ErrThreadFeatureDisabled
	}
	if threadID == "" {
		return "", common.ErrRecordNotFound
	}
	chatID, err := m.persistence.ThreadRootChatID(threadID)
	if err != nil {
		return "", err
	}
	chat, ok := m.allChats.Load(chatID)
	if !ok || !chat.Active || !chat.OneToOne() {
		return "", ErrChatNotFoundError
	}
	return chat.ID, nil
}

// ThreadSummariesByParentMessageIDs returns card data only for the requested
// parent messages, keeping summary work aligned with message pagination.
func (m *Messenger) ThreadSummariesByParentMessageIDs(chatID string, parentMessageIDs []string, participantPreviewLimit int) ([]*Thread, error) {
	if !m.featureFlags.Threads {
		return []*Thread{}, nil
	}
	return m.persistence.ThreadsWithSummariesByParentMessageIDs(chatID, parentMessageIDs, participantPreviewLimit)
}

func (m *Messenger) ThreadsByChatIDs(chatIDs []string) ([]*Thread, error) {
	if !m.featureFlags.Threads {
		return nil, ErrThreadFeatureDisabled
	}
	return m.persistence.ThreadsByChatIDs(chatIDs)
}

func (m *Messenger) senderCanCreateThread(chat *Chat, sender *ecdsa.PublicKey) (bool, error) {
	if !chat.SupportsThreads() {
		return false, ErrThreadsNotSupportedForChatType
	}

	if chat.ChatType != ChatTypeCommunityChat {
		return true, nil
	}

	community, err := m.communitiesManager.GetByIDString(chat.CommunityID)
	if err != nil {
		return false, err
	}

	return sender != nil && community.HasMember(sender), nil
}

func (m *Messenger) senderCanEditThread(chat *Chat, thread *Thread, sender *ecdsa.PublicKey) (bool, error) {
	if !chat.SupportsThreads() {
		return false, ErrThreadsNotSupportedForChatType
	}
	if sender == nil {
		return false, ErrThreadSenderRequired
	}

	senderID := contacts.ContactIDFromPublicKey(sender)
	switch chat.ChatType {
	case ChatTypeOneToOne:
		return thread.CreatorID != "" && thread.CreatorID == senderID, nil
	case ChatTypePrivateGroupChat:
		group, err := newProtocolGroupFromChat(chat)
		if err != nil {
			return false, err
		}
		if !stringSliceContains(group.Members(), senderID) {
			return false, nil
		}
		return thread.CreatorID == senderID || stringSliceContains(group.Admins(), senderID), nil
	case ChatTypeCommunityChat:
		community, err := m.communitiesManager.GetByIDString(chat.CommunityID)
		if err != nil {
			return false, err
		}
		if !community.CanView(sender, chat.CommunityChatID()) {
			return false, nil
		}
		return thread.CreatorID == senderID || community.IsPrivilegedMember(sender), nil
	default:
		return false, ErrThreadsNotSupportedForChatType
	}
}

// CreateThread creates thread metadata for an existing parent message in a chat.
// The parent message must already be stored locally. Only community members can
// create threads in community chats.
func (m *Messenger) CreateThread(chatID string, parentMessageID string) (*MessengerResponse, error) {
	return m.createThread(chatID, parentMessageID, "")
}

func (m *Messenger) createThread(chatID string, parentMessageID string, name string) (*MessengerResponse, error) {
	if !m.featureFlags.Threads {
		return nil, ErrThreadFeatureDisabled
	}

	if chatID == "" || parentMessageID == "" {
		return nil, errors.New("chatID and parentMessageID are required")
	}

	chat, ok := m.allChats.Load(chatID)
	if !ok {
		return nil, ErrChatNotFoundError
	}

	// Retry delivery of creator provenance when a prior creation dispatch
	// failed after persisting the local thread.
	thread, threadErr := m.persistence.ThreadByID(chatID, parentMessageID)
	if threadErr == nil {
		if thread.Deleted {
			return nil, ErrThreadDeleted
		}
		if thread.CreatorID == contacts.ContactIDFromPublicKey(&m.identity.PublicKey) {
			if err := m.sendThreadCreationMetadata(context.Background(), chat, thread.ThreadID, thread.Name, false); err != nil {
				return nil, err
			}
			thread, err := m.persistence.ThreadWithSummaryByID(chatID, parentMessageID)
			if err != nil {
				return nil, err
			}
			response := &MessengerResponse{}
			response.AddThread(thread)
			return response, nil
		}
		return nil, errors.New("thread already exists for this message")
	}
	if !errors.Is(threadErr, common.ErrRecordNotFound) {
		return nil, threadErr
	}

	allowed, err := m.senderCanCreateThread(chat, &m.identity.PublicKey)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, errors.New(communityMemberOnlyThreadCreationError)
	}

	parentMsg, msgErr := m.persistence.MessageByID(parentMessageID)
	if errors.Is(msgErr, sql.ErrNoRows) || errors.Is(msgErr, common.ErrRecordNotFound) {
		return nil, errors.New("parent message not found")
	}
	if msgErr != nil {
		return nil, msgErr
	}
	if parentMsg.Deleted {
		return nil, ErrThreadDeleted
	}
	if parentMsg.LocalChatID != chatID {
		return nil, errors.New("parent message not found")
	}
	if parentMsg.GetThreadId() != "" {
		return nil, ErrThreadParentInThread
	}

	name, _ = common.NormalizeThreadName(name, true)
	if name == "" {
		name, _ = common.NormalizeThreadName(parentMsg.Text, true)
	}
	if err := m.persistence.UpsertThread(parentMessageID, chatID, parentMessageID, name); err != nil {
		return nil, err
	}
	if err := m.persistence.SetThreadCreator(parentMessageID, chatID, contacts.ContactIDFromPublicKey(&m.identity.PublicKey)); err != nil {
		return nil, err
	}
	if _, err := m.persistence.AutoFollowOwnedThread(chatID, parentMessageID, contacts.ContactIDFromPublicKey(&m.identity.PublicKey)); err != nil {
		return nil, err
	}
	if err := m.dispatchThreadCreationMetadata(context.Background(), chat, parentMessageID, name); err != nil {
		return nil, err
	}

	thread, err = m.persistence.ThreadWithSummaryByID(chatID, parentMessageID)
	if err != nil {
		return nil, err
	}

	response := &MessengerResponse{}
	response.AddThread(thread)
	return response, nil
}

const (
	// pendingThreadMetadataTTL roughly matches store-node history retention:
	// creation metadata older than this is unlikely to still arrive.
	pendingThreadMetadataTTL          = 30 * 24 * time.Hour
	maxPendingThreadMetadataPerSigner = 10
	maxPendingThreadMetadataPerChat   = 100
)

// bufferPendingThreadMetadata stores a rename that cannot be authorized until
// the thread's creation metadata arrives. The buffer is bounded per signer and
// per chat, and entries expire, so renames for thread IDs that never get
// created cannot grow the database indefinitely. Renames over quota are dropped.
func (m *Messenger) bufferPendingThreadMetadata(chat *Chat, metadata *ThreadMetadata, name string) error {
	return m.bufferPendingThreadOperation(chat, metadata, name, false)
}

func (m *Messenger) bufferPendingThreadOperation(chat *Chat, metadata *ThreadMetadata, name string, deleted bool, timestamp ...uint64) error {
	var at uint64
	if len(timestamp) > 0 {
		at = timestamp[0]
	}
	if metadata.SigPubKey == nil {
		return ErrThreadSenderRequired
	}
	now := m.getTimesource().GetCurrentTime()
	ttl := uint64(pendingThreadMetadataTTL.Milliseconds())
	expireBefore := uint64(0)
	if now > ttl {
		expireBefore = now - ttl
	}
	stored, err := m.persistence.SavePendingThreadMetadata(&PendingThreadMetadata{
		Deleted:      deleted,
		DeletedAt:    at,
		ChatID:       chat.ID,
		ThreadID:     metadata.ThreadId,
		SignerPubKey: crypto.CompressPubkey(metadata.SigPubKey),
		Name:         name,
		Clock:        metadata.Clock,
		ReceivedAt:   now,
	}, PendingThreadMetadataLimits{
		MaxPerSigner: maxPendingThreadMetadataPerSigner,
		MaxPerChat:   maxPendingThreadMetadataPerChat,
		ExpireBefore: expireBefore,
	})
	if err != nil {
		return err
	}
	if !stored {
		m.logger.Debug("dropping pending thread rename over quota",
			zap.String("chatID", chat.ID), zap.String("threadID", metadata.ThreadId))
	}
	return nil
}

// applyPendingThreadMetadata replays operations buffered before the creation
// metadata, now that the creator is known. Renames from signers that are not
// allowed to edit the thread, or not newer than the creation, are discarded.
// All buffered operations for the thread are removed afterwards.
func (m *Messenger) applyPendingThreadMetadata(chat *Chat, threadID string, creationClock uint64) (bool, []*ActivityCenterNotification, error) {
	pending, err := m.persistence.PendingThreadMetadata(chat.ID, threadID)
	if err != nil || len(pending) == 0 {
		return false, nil, err
	}
	thread, err := m.persistence.ThreadByID(chat.ID, threadID)
	if err != nil {
		return false, nil, err
	}

	applied := false
	var notifications []*ActivityCenterNotification
	for _, operation := range pending {
		logger := m.logger.With(zap.String("chatID", chat.ID), zap.String("threadID", threadID), zap.Uint64("clock", operation.Clock))
		if !operation.Deleted && operation.Clock <= creationClock {
			logger.Debug("discarding stale pending thread operation")
			continue
		}
		signer, err := crypto.DecompressPubkey(operation.SignerPubKey)
		if err != nil {
			logger.Debug("discarding pending thread operation with invalid signer", zap.Error(err))
			continue
		}
		var allowed bool
		if operation.Deleted {
			allowed, err = m.senderCanDeleteThread(chat, thread, signer)
		} else {
			allowed, err = m.senderCanEditThread(chat, thread, signer)
		}
		if err != nil {
			return false, nil, err
		}
		if !allowed {
			logger.Debug("discarding unauthorized pending thread operation")
			continue
		}
		if operation.Deleted {
			deletedNotifications, err := m.persistence.SoftDeleteThread(chat.ID, threadID, operation.Clock, contacts.ContactIDFromPublicKey(signer), operation.DeletedAt)
			if err != nil {
				return false, nil, err
			}
			notifications = append(notifications, deletedNotifications...)
			applied = true
			continue
		}
		updated, err := m.persistence.UpdateThreadMetadata(chat.ID, threadID, operation.Name, operation.Clock)
		if err != nil {
			return false, nil, err
		}
		applied = applied || updated
	}

	return applied, notifications, m.persistence.DeletePendingThreadMetadata(chat.ID, threadID)
}

func (m *Messenger) dispatchThreadCreationMetadata(ctx context.Context, chat *Chat, threadID, name string) error {
	return m.sendThreadCreationMetadata(ctx, chat, threadID, name, true)
}

func (m *Messenger) sendThreadCreationMetadata(ctx context.Context, chat *Chat, threadID, name string, updateName bool) error {
	clock, _ := chat.NextClockAndTimestamp(m.getTimesource())
	metadata := &ThreadMetadata{ThreadMetadata: &protobuf.ThreadMetadata{
		Clock: clock, ChatId: chat.ID, ThreadId: threadID, Name: name,
		CreatorId: contacts.ContactIDFromPublicKey(&m.identity.PublicKey),
	}}
	encoded, err := m.encodeChatEntity(chat, metadata)
	if err != nil {
		return err
	}
	if updateName {
		updated, err := m.persistence.UpdateThreadMetadata(chat.ID, threadID, name, clock)
		if err != nil {
			return err
		}
		if !updated {
			return errors.New("thread creation metadata update was superseded")
		}
	}
	_, err = m.dispatchMessage(ctx, common.RawMessage{
		LocalChatID: chat.ID, Payload: encoded,
		MessageType:          protobuf.ApplicationMetadataMessage_THREAD_METADATA,
		SkipGroupMessageWrap: true, ResendType: chat.DefaultResendType(),
	})
	return err
}

func (m *Messenger) EditThread(ctx context.Context, request *requests.EditThread) (*MessengerResponse, error) {
	if !m.featureFlags.Threads {
		return nil, ErrThreadFeatureDisabled
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	name, overlong := common.NormalizeThreadNameForRenaming(*request.Name, false)
	if name == "" {
		return nil, requests.ErrEditThreadInvalidName
	}
	if overlong {
		return nil, requests.ErrEditThreadNameTooLongForRenaming
	}
	chat, ok := m.allChats.Load(request.ChatID)
	if !ok {
		return nil, ErrChatNotFoundError
	}
	thread, err := m.persistence.ThreadByID(request.ChatID, request.ThreadID)
	if err != nil {
		return nil, err
	}
	if thread.Deleted {
		return nil, ErrThreadDeleted
	}
	allowed, err := m.senderCanEditThread(chat, thread, &m.identity.PublicKey)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, errors.New(threadEditPermissionError)
	}
	clock, _ := chat.NextClockAndTimestamp(m.getTimesource())
	metadata := &ThreadMetadata{ThreadMetadata: &protobuf.ThreadMetadata{
		Clock: clock, ChatId: chat.ID, ThreadId: thread.ThreadID, Name: name,
	}}
	encoded, err := m.encodeChatEntity(chat, metadata)
	if err != nil {
		return nil, err
	}
	updated, err := m.persistence.UpdateThreadMetadata(chat.ID, thread.ThreadID, name, clock)
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, errors.New("thread metadata update was superseded")
	}
	if _, err := m.dispatchMessage(ctx, common.RawMessage{
		LocalChatID: chat.ID, Payload: encoded,
		MessageType:          protobuf.ApplicationMetadataMessage_THREAD_METADATA,
		SkipGroupMessageWrap: true, ResendType: chat.DefaultResendType(),
	}); err != nil {
		return nil, err
	}
	thread, err = m.persistence.ThreadWithSummaryByID(chat.ID, thread.ThreadID)
	if err != nil {
		return nil, err
	}
	response := &MessengerResponse{}
	response.AddThread(thread)
	return response, nil
}

// StartThreadFromNewMessage sends the supplied message or image album as the thread root.
func (m *Messenger) StartThreadFromNewMessage(ctx context.Context, request *requests.StartThreadFromNewMessage) (*MessengerResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}

	if !m.featureFlags.Threads {
		return nil, ErrThreadFeatureDisabled
	}

	message := request.Message
	chat, ok := m.allChats.Load(message.ChatId)
	if !ok {
		return nil, ErrChatNotFoundError
	}

	allowed, err := m.senderCanCreateThread(chat, &m.identity.PublicKey)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, errors.New(communityMemberOnlyThreadCreationError)
	}

	name, _ := common.NormalizeThreadName(request.ThreadName, true)
	if name == "" {
		name, _ = common.NormalizeThreadName(message.Text, true)
	}
	if name == "" {
		return nil, errors.New("thread name or message text is required")
	}

	var album []*common.Message
	if len(request.ImagePaths) != 0 {
		album, err = prepareThreadRootAlbum(message, request.ImagePaths)
		if err != nil {
			return nil, err
		}
		message = album[0]
		album = album[1:]
	}

	message.StartsThread = true
	rootResponse, err := m.sendChatMessage(ctx, message)
	if err != nil {
		return nil, err
	}

	rootMessages := rootResponse.Messages()
	if len(rootMessages) != 1 || rootMessages[0].ID == "" {
		return nil, errors.New("thread root message was not created")
	}

	threadID := rootMessages[0].ID
	threadResponse, err := m.createThread(chat.ID, threadID, request.ThreadName)
	if err != nil {
		return nil, err
	}

	response := &MessengerResponse{}
	if err := response.Merge(rootResponse); err != nil {
		return nil, err
	}
	if err := response.Merge(threadResponse); err != nil {
		return nil, err
	}
	// The other images are part of the parent-chat album. Only the first
	// image is the thread parent, and none of the other images are replies.
	for _, image := range album {
		imageResponse, err := m.SendChatMessage(ctx, image)
		if err == nil {
			err = response.Merge(imageResponse)
		}
		if err != nil {
			response.ThreadAlbumFailedImages++
			m.logger.Warn("Failed to send a thread root album image", zap.Error(err))
		}
	}
	return response, nil
}

func prepareThreadRootAlbum(template *common.Message, paths []string) ([]*common.Message, error) {
	albumID := ""
	if len(paths) > 1 {
		id, err := uuid.NewRandom()
		if err != nil {
			return nil, err
		}
		albumID = id.String()
	}
	album := make([]*common.Message, 0, len(paths))
	for _, path := range paths {
		if path == "" {
			return nil, errors.New("thread root image path is empty")
		}
		image := common.NewMessage()
		image.ChatId = template.ChatId
		image.ContentType = protobuf.ChatMessage_IMAGE
		image.Text = template.Text
		image.EnsName = template.EnsName
		image.PaymentRequests = template.PaymentRequests
		image.LinkPreviews = template.LinkPreviews
		image.StatusLinkPreviews = template.StatusLinkPreviews
		image.Payload = &protobuf.ChatMessage_Image{Image: &protobuf.ImageMessage{}}
		if albumID != "" {
			if err := image.SetAlbumIDAndImagesCount(albumID, uint32(len(paths))); err != nil {
				return nil, err
			}
		}
		// Load all images before publishing the root, so an invalid image
		// cannot leave the thread with an incomplete album.
		image.ImagePath = path
		if err := image.LoadImage(); err != nil {
			return nil, err
		}
		image.ImagePath = ""
		album = append(album, image)
	}
	return album, nil
}

func (m *Messenger) addThreadsToResponse(response *MessengerResponse, messages []*common.Message) error {
	if !m.featureFlags.Threads || response == nil || len(messages) == 0 {
		return nil
	}

	seen := make(map[string]struct{})
	for _, message := range messages {
		if message == nil {
			continue
		}

		threadID := message.GetThreadId()
		if threadID == "" {
			continue
		}

		chatID := message.LocalChatID
		if chatID == "" {
			continue
		}

		key := threadKey(chatID, threadID)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}

		thread, err := m.persistence.ThreadWithSummaryByID(chatID, threadID)
		if errors.Is(err, common.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return err
		}

		response.AddThread(thread)
	}

	return nil
}

// addAffectedThreadToResponse includes the recalculated thread summary in the
// same response as a message change, so clients do not need to refetch it.
func (m *Messenger) addAffectedThreadToResponse(response *MessengerResponse, message *common.Message) error {
	if !m.featureFlags.Threads || response == nil || message == nil {
		return nil
	}

	if threadID := message.GetThreadId(); threadID != "" {
		thread, err := m.persistence.ThreadWithSummaryByID(message.LocalChatID, threadID)
		if errors.Is(err, common.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		response.AddThread(thread)
		return nil
	}

	threads, err := m.persistence.ThreadsWithSummariesByParentMessageIDs(
		message.LocalChatID, []string{message.ID}, defaultThreadParticipantPreviewLimit)
	if err != nil {
		return err
	}
	for _, thread := range threads {
		if chat, ok := m.allChats.Load(message.LocalChatID); ok && thread.Deleted {
			if err := m.addDeletedThreadToResponse(response, chat, thread); err != nil {
				return err
			}
		} else {
			response.AddThread(thread)
		}
	}
	return nil
}
