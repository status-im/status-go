package protocol

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/golang/protobuf/proto"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/images"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
)

type InstallationIDProvider interface {
	GetInstallationID() string
	Validate() error
}

func cloneInstallation(installation *messagingtypes.Installation) *messagingtypes.Installation {
	cloned := *installation
	if installation.InstallationMetadata != nil {
		metadata := *installation.InstallationMetadata
		cloned.InstallationMetadata = &metadata
	}
	return &cloned
}

func (m *Messenger) EnableInstallationAndSync(request *requests.EnableInstallationAndSync) (*MessengerResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}

	installation, err := m.EnableInstallation(request.InstallationID)
	if err != nil {
		return nil, err
	}

	response := &MessengerResponse{}
	response.AddInstallation(installation)

	pairResponse, err := m.SendPairInstallation(context.Background(), request.InstallationID, nil)
	if err != nil {
		return nil, err
	}

	if err = m.SyncDevices(context.Background(), "", "", false, nil); err != nil {
		return nil, err
	}

	if err = m.deleteNotification(pairResponse, request.InstallationID); err != nil {
		return nil, err
	}

	if err = pairResponse.Merge(response); err != nil {
		return nil, err
	}

	return pairResponse, nil
}

func (m *Messenger) EnableInstallationAndPair(request InstallationIDProvider) (*MessengerResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}

	myIdentity := crypto.CompressPubkey(&m.identity.PublicKey)
	timestamp := time.Now().UnixNano()
	installationID := request.GetInstallationID()

	installation := &messagingtypes.Installation{
		ID:        installationID,
		Enabled:   true,
		Version:   2,
		Timestamp: timestamp,
	}

	m.installationMutex.Lock()
	_, err := m.messaging.AddInstallation(myIdentity, timestamp, installation, true)
	if err != nil {
		m.installationMutex.Unlock()
		return nil, err
	}
	i, ok := m.allInstallations.Load(installationID)
	if !ok {
		i = installation
	} else {
		i = cloneInstallation(i)
		i.Enabled = true
	}
	m.allInstallations.Store(installationID, i)
	m.installationMutex.Unlock()
	response, err := m.SendPairInstallation(context.Background(), request.GetInstallationID(), nil)
	if err != nil {
		return nil, err
	}

	notification := &ActivityCenterNotification{
		ID:             types.FromHex(installationID),
		Type:           ActivityCenterNotificationTypeNewInstallationCreated,
		InstallationID: m.installationID, // Put our own installation ID, as we're the initiator of the pairing
		Timestamp:      m.getTimesource().GetCurrentTime(),
		Read:           false,
		Deleted:        false,
		UpdatedAt:      m.GetCurrentTimeInMillis(),
	}

	err = m.addActivityCenterNotification(response, notification, nil)
	if err != nil {
		return nil, err
	}
	return response, err
}

// SendPairInstallation sends a pair installation message
func (m *Messenger) SendPairInstallation(ctx context.Context, targetInstallationID string, rawMessageHandler RawMessageHandler) (*MessengerResponse, error) {
	if rawMessageHandler == nil && targetInstallationID == "" {
		return nil, errors.New("target installation ID is required for network pairing")
	}

	var err error
	var response MessengerResponse

	installation, ok := m.allInstallations.Load(m.installationID)
	if !ok {
		return nil, errors.New("no installation found")
	}

	if installation.InstallationMetadata == nil {
		return nil, errors.New("no installation metadata")
	}

	clock, chat := m.getLastClockWithRelatedChat()

	pairMessage := &protobuf.SyncPairInstallation{
		Clock:                clock,
		Name:                 installation.InstallationMetadata.Name,
		InstallationId:       installation.ID,
		DeviceType:           installation.InstallationMetadata.DeviceType,
		Version:              installation.Version,
		TargetInstallationId: targetInstallationID,
	}
	encodedMessage, err := proto.Marshal(pairMessage)
	if err != nil {
		return nil, err
	}

	if rawMessageHandler == nil {
		rawMessageHandler = m.dispatchPairInstallationMessage
	}
	_, err = rawMessageHandler(ctx, common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_PAIR_INSTALLATION,
	})
	if err != nil {
		return nil, err
	}

	response.AddChat(chat)

	chat.LastClockValue = clock
	err = m.saveChat(chat)
	if err != nil {
		return nil, err
	}
	return &response, nil
}

// SyncDevices sends all public chats and contacts to paired devices
// Also sends all messages if enabled
// TODO remove use of photoPath in contacts
func (m *Messenger) SyncDevices(ctx context.Context, ensName, photoPath string, messageSyncEnabled bool, rawMessageHandler RawMessageHandler) (err error) {
	isLocalPairing := true
	if rawMessageHandler == nil {
		isLocalPairing = false
		rawMessageHandler = m.dispatchMessage
	}

	myID := contacts.ContactIDFromPublicKey(&m.identity.PublicKey)

	displayName, err := m.settings.DisplayName()
	if err != nil {
		return err
	}

	if _, err = m.sendContactUpdate(ctx, myID, displayName, ensName, photoPath, m.account.GetCustomizationColor(), rawMessageHandler); err != nil {
		return err
	}

	m.allChats.Range(func(chatID string, chat *Chat) bool {
		if !chat.shouldBeSynced() {
			return true

		}
		err = m.syncChat(ctx, chat, rawMessageHandler)
		return err == nil
	})
	if err != nil {
		return err
	}

	m.allContacts.Range(func(contactID string, contact *contacts.Contact) bool {
		if contact.LocalNickname == "" && !contact.Added() && !contact.HasAddedUs() && !contact.Blocked {
			return true
		}

		if contact.ID == myID {
			return true
		}
		canonicalID, err := contacts.ContactIDFromPublicKeyString(contact.ID)
		if err == nil && canonicalID == myID {
			return true
		}

		if err = m.syncContact(ctx, contact, rawMessageHandler); err != nil {
			return false
		}
		return true
	})

	cs, err := m.communitiesManager.JoinedAndPendingCommunitiesWithRequests()
	if err != nil {
		return err
	}
	for _, c := range cs {
		if err = m.syncCommunity(ctx, c, rawMessageHandler); err != nil {
			return err
		}
	}

	bookmarks, err := m.browserDatabase.GetBookmarks()
	if err != nil {
		return err
	}
	for _, b := range bookmarks {
		if err = m.SyncBookmark(ctx, b, rawMessageHandler); err != nil {
			return err
		}
	}

	trustedUsers, err := m.verificationDatabase.GetAllTrustStatus()
	if err != nil {
		return err
	}
	for id, ts := range trustedUsers {
		if err = m.SyncTrustedUser(ctx, id, ts, rawMessageHandler); err != nil {
			return err
		}
	}

	verificationRequests, err := m.verificationDatabase.GetVerificationRequests()
	if err != nil {
		return err
	}
	for i := range verificationRequests {
		if err = m.SyncVerificationRequest(ctx, &verificationRequests[i], rawMessageHandler); err != nil {
			return err
		}
	}

	err = m.syncSettings(rawMessageHandler)
	if err != nil {
		return err
	}

	err = m.syncProfilePicturesFromDatabase(rawMessageHandler)
	if err != nil {
		return err
	}

	if err = m.syncLatestContactRequests(ctx, rawMessageHandler); err != nil {
		return err
	}

	// we have to sync deleted keypairs as well
	keypairs, err := m.settings.GetAllKeypairs()
	if err != nil {
		return err
	}

	for _, kp := range keypairs {
		err = m.syncKeypair(kp, rawMessageHandler)
		if err != nil {
			return err
		}
	}

	// we have to sync deleted watch only accounts as well
	woAccounts, err := m.settings.GetAllWatchOnlyAccounts()
	if err != nil {
		return err
	}

	for _, woAcc := range woAccounts {
		err = m.syncWalletAccount(woAcc, rawMessageHandler)
		if err != nil {
			return err
		}
	}

	savedAddresses, err := m.savedAddressesManager.GetRawSavedAddresses()
	if err != nil {
		return err
	}

	for i := range savedAddresses {
		sa := savedAddresses[i]

		err = m.syncSavedAddress(ctx, sa, rawMessageHandler)
		if err != nil {
			return err
		}
	}

	if err = m.syncEnsUsernameDetails(ctx, rawMessageHandler); err != nil {
		return err
	}

	if err = m.syncDeleteForMeMessage(ctx, rawMessageHandler); err != nil {
		return err
	}

	err = m.syncAccountsPositions(rawMessageHandler)
	if err != nil {
		return err
	}

	err = m.syncProfileShowcasePreferences(context.Background(), rawMessageHandler)
	if err != nil {
		return err
	}

	// Only sync messages when enabled by the user and on local pairing
	// This is to avoid as much as possible the possibility of breaching user privacy
	if messageSyncEnabled && isLocalPairing {
		err = m.syncMessages(ctx, rawMessageHandler)
		if err != nil {
			return err
		}
	}

	return nil
}

func (m *Messenger) syncProfilePictures(rawMessageHandler RawMessageHandler, identityImages []*images.IdentityImage) error {
	if !m.hasPairedDevices() {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pictures := make([]*protobuf.SyncProfilePicture, len(identityImages))
	clock, chat := m.getLastClockWithRelatedChat()
	for i, image := range identityImages {
		p := &protobuf.SyncProfilePicture{}
		p.Name = image.Name
		p.Payload = image.Payload
		p.Width = uint32(image.Width)
		p.Height = uint32(image.Height)
		p.FileSize = uint32(image.FileSize)
		p.ResizeTarget = uint32(image.ResizeTarget)
		if image.Clock == 0 {
			p.Clock = clock
		} else {
			p.Clock = image.Clock
		}
		pictures[i] = p
	}

	message := &protobuf.SyncProfilePictures{}
	message.KeyUid = m.account.KeyUID
	message.Pictures = pictures

	encodedMessage, err := proto.Marshal(message)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_PROFILE_PICTURES,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}

	chat.LastClockValue = clock
	return m.saveChat(chat)
}

func (m *Messenger) syncLatestContactRequests(ctx context.Context, rawMessageHandler RawMessageHandler) error {
	latestContactRequests, err := m.persistence.LatestContactRequests()

	if err != nil {
		return err
	}

	for _, r := range latestContactRequests {
		if r.ContactRequestState == common.ContactRequestStateAccepted || r.ContactRequestState == common.ContactRequestStateDismissed {
			accepted := r.ContactRequestState == common.ContactRequestStateAccepted
			err = m.syncContactRequestDecision(ctx, r.MessageID, r.ContactID, accepted, rawMessageHandler)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Messenger) syncContactRequestDecision(ctx context.Context, requestID, contactId string, accepted bool, rawMessageHandler RawMessageHandler) error {
	m.logger.Info("syncContactRequestDecision", zap.Any("from", requestID))
	if !m.hasPairedDevices() {
		return nil
	}

	if contactId == "" || requestID == "" {
		return errors.New("invalid contact request parameters")
	}

	clock, chat := m.getLastClockWithRelatedChat()

	var status protobuf.SyncContactRequestDecision_DecisionStatus
	if accepted {
		status = protobuf.SyncContactRequestDecision_ACCEPTED
	} else {
		status = protobuf.SyncContactRequestDecision_DECLINED
	}

	message := &protobuf.SyncContactRequestDecision{
		RequestId:      requestID,
		ContactId:      contactId,
		Clock:          clock,
		DecisionStatus: status,
	}

	encodedMessage, err := proto.Marshal(message)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_CONTACT_REQUEST_DECISION,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}

	return nil
}

func (m *Messenger) getLastClockWithRelatedChat() (uint64, *Chat) {
	chatID := contacts.ContactIDFromPublicKey(&m.identity.PublicKey)

	chat, ok := m.allChats.Load(chatID)
	if !ok {
		chat = OneToOneFromPublicKey(&m.identity.PublicKey, m.getTimesource())
		// We don't want to show the chat to the user
		chat.Active = false
	}

	m.allChats.Store(chat.ID, chat)
	clock, _ := chat.NextClockAndTimestamp(m.getTimesource())

	return clock, chat
}

func (m *Messenger) syncProfilePicturesFromDatabase(rawMessageHandler RawMessageHandler) error {
	keyUID := m.account.KeyUID
	identityImages, err := m.multiAccounts.GetIdentityImages(keyUID)
	if err != nil {
		return err
	}
	return m.syncProfilePictures(rawMessageHandler, identityImages)
}

func (m *Messenger) syncMessages(ctx context.Context, rawMessageHandler RawMessageHandler) error {
	backupMessages, err := m.persistence.AllMessagesForBackup()
	if err != nil {
		return err
	}

	// Sync messages in batches of 100
	for batch := range slices.Chunk(backupMessages, 100) {
		batchMsg := &protobuf.BackedUpMessageBatch{Messages: batch}

		if err := m.syncBackedUpMessageBatch(ctx, rawMessageHandler, batchMsg); err != nil {
			return err
		}
	}

	threads, err := m.persistence.AllThreadsForBackup()
	if err != nil {
		return err
	}
	for batch := range slices.Chunk(threads, 100) {
		if err := m.syncBackedUpMessageBatch(ctx, rawMessageHandler, &protobuf.BackedUpMessageBatch{Threads: batch}); err != nil {
			return err
		}
	}

	return nil
}

func (m *Messenger) syncBackedUpMessageBatch(ctx context.Context, rawMessageHandler RawMessageHandler, batch *protobuf.BackedUpMessageBatch) error {
	encodedMessage, err := proto.Marshal(batch)
	if err != nil {
		return err
	}

	_, chat := m.getLastClockWithRelatedChat()
	_, err = rawMessageHandler(ctx, common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_BACKED_UP_MESSAGE_BATCH,
		ResendType:  common.ResendTypeDataSync,
	})
	return err
}

func (m *Messenger) InitInstallations() error {
	installations, err := m.messaging.GetOurInstallations(&m.identity.PublicKey)
	if err != nil {
		return err
	}

	for _, installation := range installations {
		m.allInstallations.Store(installation.ID, installation)
	}

	err = m.setInstallationHostname()
	if err != nil {
		return err
	}

	return nil
}

func (m *Messenger) Installations() []*messagingtypes.Installation {
	installations := make([]*messagingtypes.Installation, m.allInstallations.Len())

	var i = 0
	m.allInstallations.Range(func(installationID string, installation *messagingtypes.Installation) (shouldContinue bool) {
		installations[i] = installation
		i++
		return true
	})
	return installations
}

func (m *Messenger) setInstallationMetadata(id string, data *messagingtypes.InstallationMetadata) error {
	if data == nil {
		return errors.New("no installation metadata")
	}
	m.installationMutex.Lock()
	defer m.installationMutex.Unlock()

	installation, ok := m.allInstallations.Load(id)
	if !ok {
		return errors.New("no installation found")
	}

	if err := m.messaging.SetInstallationMetadata(m.IdentityPublicKey(), id, data); err != nil {
		return err
	}
	updated := cloneInstallation(installation)
	metadata := *data
	updated.InstallationMetadata = &metadata
	m.allInstallations.Store(id, updated)
	return nil
}

func (m *Messenger) SetInstallationMetadata(id string, data *messagingtypes.InstallationMetadata) error {
	return m.setInstallationMetadata(id, data)
}

func (m *Messenger) SetInstallationName(id string, name string) error {
	m.installationMutex.Lock()
	defer m.installationMutex.Unlock()

	installation, ok := m.allInstallations.Load(id)
	if !ok {
		return errors.New("no installation found")
	}

	if installation.InstallationMetadata == nil {
		return errors.New("no installation metadata")
	}
	if err := m.messaging.SetInstallationName(m.IdentityPublicKey(), id, name); err != nil {
		return err
	}
	updated := cloneInstallation(installation)
	updated.InstallationMetadata.Name = name
	m.allInstallations.Store(id, updated)
	return nil
}

// EnableInstallation enables an installation and returns the installation
func (m *Messenger) EnableInstallation(id string) (*messagingtypes.Installation, error) {
	m.installationMutex.Lock()
	defer m.installationMutex.Unlock()

	installation, ok := m.allInstallations.Load(id)
	if !ok {
		return nil, errors.New("no installation found")
	}

	err := m.messaging.EnableInstallation(&m.identity.PublicKey, id)
	if err != nil {
		return nil, err
	}
	updated := cloneInstallation(installation)
	updated.Enabled = true
	m.allInstallations.Store(id, updated)
	return updated, nil
}

func (m *Messenger) DisableInstallation(id string) error {
	m.installationMutex.Lock()
	defer m.installationMutex.Unlock()

	installation, ok := m.allInstallations.Load(id)
	if !ok {
		return errors.New("no installation found")
	}

	err := m.messaging.DisableInstallation(&m.identity.PublicKey, id)
	if err != nil {
		return err
	}
	updated := cloneInstallation(installation)
	updated.Enabled = false
	m.allInstallations.Store(id, updated)
	return nil
}

func (m *Messenger) DeleteInstallation(id string) error {
	m.installationMutex.Lock()
	defer m.installationMutex.Unlock()

	_, ok := m.allInstallations.Load(id)
	if !ok {
		return errors.New("no installation found")
	}

	err := m.messaging.DeleteInstallation(&m.identity.PublicKey, id)
	if err != nil {
		return err
	}

	m.allInstallations.Delete(id)
	return nil
}
