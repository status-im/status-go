package protocol

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/lib/pq"
	"github.com/status-im/markdown"

	"github.com/status-im/status-go/internal/db/sqlutil"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/protobuf"
)

func (db sqlitePersistence) IsSDSMessageProcessed(messageID string) (bool, error) {
	var processed bool
	err := db.db.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM processed_sds_messages WHERE message_id = ?)`,
		messageID,
	).Scan(&processed)
	return processed, err
}

func (db sqlitePersistence) MarkSDSMessagesProcessed(messageIDs map[string]bool, processedAt uint64) error {
	if len(messageIDs) == 0 {
		return nil
	}
	tx, err := db.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for id := range messageIDs {
		if _, err := tx.Exec(`INSERT INTO processed_sds_messages (message_id, processed_at) VALUES (?, ?)
			ON CONFLICT(message_id) DO NOTHING`, id, processedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (db sqlitePersistence) CleanProcessedSDSMessages(before uint64) error {
	_, err := db.db.Exec(`DELETE FROM processed_sds_messages WHERE processed_at < ?`, before)
	return err
}

var basicMessagesSelectQuery = `
SELECT    %s %s
FROM      user_messages m1
LEFT JOIN user_messages m2
ON        m1.response_to = m2.id AND m1.local_chat_id = m2.local_chat_id
LEFT JOIN contacts c
ON        m1.source = c.id
LEFT JOIN discord_messages dm
ON        m1.discord_message_id = dm.id
LEFT JOIN discord_message_authors dm_author
ON        dm.author_id = dm_author.id
LEFT JOIN discord_message_attachments dm_attachment
ON        dm.id = dm_attachment.discord_message_id
LEFT JOIN discord_messages m2_dm
ON        m2.discord_message_id = m2_dm.id
LEFT JOIN discord_message_authors m2_dm_author
ON        m2_dm.author_id = m2_dm_author.id
LEFT JOIN bridge_messages bm
ON        m1.id = bm.user_messages_id
LEFT JOIN bridge_messages bm_response
ON        m2.id = bm_response.user_messages_id
LEFT JOIN pin_messages pm
ON 	      m1.id = pm.message_id AND pm.pinned = 1
`

var basicInsertDiscordMessageAuthorQuery = `INSERT OR REPLACE INTO discord_message_authors(id,name,discriminator,nickname,avatar_url, avatar_image_payload) VALUES (?,?,?,?,?,?)`

const cursor = "substr('0000000000000000000000000000000000000000000000000000000000000000' || m1.clock_value, -64, 64) || m1.id"
const cursorField = cursor + " as cursor"

var caseSensitiveSearchCond = "(m1.text LIKE '%' || ? || '%' OR bm.content LIKE '%' || ? || '%' OR dm.content LIKE '%' || ? || '%')"
var caseInsensitiveSearchCond = "(LOWER(m1.text) LIKE LOWER('%' || ? || '%') OR LOWER(bm.content) LIKE LOWER('%' || ? || '%') OR LOWER(dm.content) LIKE LOWER('%' || ? || '%'))"

type Thread struct {
	MuteRevision             uint64             `json:"muteRevision,omitempty"`
	Muted                    bool               `json:"muted"`
	MuteTill                 time.Time          `json:"muteTill"`
	Deleted                  bool               `json:"deleted"`
	DeletedAt                uint64             `json:"deletedAt"`
	DeletedClock             uint64             `json:"deletedClock"`
	DeletedBy                string             `json:"deletedBy,omitempty"`
	ThreadID                 string             `json:"threadId"`
	ChatID                   string             `json:"chatId"`
	ParentMessageID          string             `json:"parentMessageId"`
	Name                     string             `json:"name"`
	CreatorID                string             `json:"creatorId,omitempty"`
	CreatorPending           bool               `json:"-"`
	ReadMessagesAtClockValue uint64             `json:"readMessagesAtClockValue"`
	UnviewedMessagesCount    uint               `json:"unviewedMessagesCount"`
	UnviewedMentionsCount    uint               `json:"unviewedMentionsCount"`
	MessagesCount            uint               `json:"messagesCount"`
	ParticipantsCount        uint               `json:"participantsCount"`
	ParticipantsPreviewIDs   []string           `json:"participantsPreviewIds"`
	LastMessage              *ThreadLastMessage `json:"lastMessage,omitempty"`
	// LastActivityAt is the latest new message time (ms), initially the thread creation time.
	LastActivityAt uint64 `json:"lastActivityAt"`
	// Archived is derived from LastActivityAt and the thread inactivity TTL.
	Archived bool `json:"archived"`
	// Followed threads are shown in the chat list; others only in the message view.
	Followed bool `json:"followed"`
	// FollowedClock is 0 until the user explicitly follows or unfollows.
	FollowedClock uint64 `json:"-"`
}

const defaultThreadParticipantPreviewLimit = 6

type ThreadLastMessage struct {
	From      string `json:"from"`
	Text      string `json:"text"`
	Timestamp uint64 `json:"timestamp"`
}

// queryThreadsSummaries enriches an already loaded, bounded set of threads in
// one query. Callers should pass threads associated with a message page, event,
// or bounded restore batch, rather than every thread in a chat.
func (db sqlitePersistence) queryThreadsSummaries(queryer threadSummaryQuerier, threads []*Thread, participantPreviewLimit int) error {
	if len(threads) == 0 {
		return nil
	}

	threadByID := make(map[string]*Thread, len(threads))
	args := make([]interface{}, 0, len(threads))
	for _, thread := range threads {
		if thread.Deleted {
			continue
		}
		thread.ParticipantsPreviewIDs = make([]string, 0)
		thread.ParticipantsCount = 0
		thread.MessagesCount = 0
		thread.LastMessage = nil
		threadByID[thread.ThreadID] = thread
		args = append(args, thread.ThreadID)
	}

	if len(args) == 0 {
		return nil
	}
	placeholders := strings.Repeat(",?", len(args))[1:]

	summaryArgs := make([]interface{}, 0, len(args)*2+1)
	summaryArgs = append(summaryArgs, args...)
	summaryArgs = append(summaryArgs, args...)
	summaryArgs = append(summaryArgs, participantPreviewLimit)
	// The latest-message key uses the same clock/id ordering as message pagination.
	// Aggregate its ID instead of ranking and carrying every message's text.
	// nolint: gosec
	summaryQuery := fmt.Sprintf(`
		WITH candidates AS (
			SELECT
				threads.thread_id AS summary_thread_id,
				user_messages.id,
				user_messages.source,
				user_messages.clock_value,
				1 AS is_thread_creator
			FROM threads
			JOIN user_messages ON user_messages.id = threads.parent_message_id
			WHERE NOT threads.deleted AND threads.thread_id IN (%s)
			UNION ALL
			SELECT thread_id, id, source, clock_value, 0
			FROM user_messages
			WHERE thread_id IN (%s)
				AND NOT deleted
				AND NOT deleted_for_me
		), aggregates AS (
			SELECT
				summary_thread_id,
				COUNT(1) AS messages_count,
				substr(
					MAX(
						substr(
							'0000000000000000000000000000000000000000000000000000000000000000' || clock_value,
							-64, 64
						) || id
					),
					65
				) AS latest_message_id
			FROM candidates
			GROUP BY summary_thread_id
		), participants AS (
			SELECT
				summary_thread_id,
				source,
				MAX(is_thread_creator) AS is_thread_creator,
				MAX(clock_value) AS latest_clock
			FROM candidates
			WHERE source <> ''
			GROUP BY summary_thread_id, source
		), participant_counts AS (
			SELECT summary_thread_id, COUNT(1) AS participants_count
			FROM participants
			GROUP BY summary_thread_id
		), ranked_participants AS (
			SELECT
				summary_thread_id,
				source,
				is_thread_creator,
				latest_clock,
				ROW_NUMBER() OVER (
					PARTITION BY summary_thread_id
					ORDER BY is_thread_creator DESC, latest_clock DESC, source
				) AS row_number
			FROM participants
		)
		SELECT
			aggregates.summary_thread_id,
			aggregates.messages_count,
			COALESCE(participant_counts.participants_count, 0),
			COALESCE(ranked_participants.source, ''),
			latest_message.source,
			latest_message.text,
			latest_message.timestamp
		FROM aggregates
		JOIN user_messages latest_message ON latest_message.id = aggregates.latest_message_id
		LEFT JOIN participant_counts ON participant_counts.summary_thread_id = aggregates.summary_thread_id
		LEFT JOIN ranked_participants
			ON ranked_participants.summary_thread_id = aggregates.summary_thread_id
			AND ranked_participants.row_number <= ?
		ORDER BY
			aggregates.summary_thread_id,
			ranked_participants.row_number`, placeholders, placeholders)
	rows, err := queryer.QueryContext(context.Background(), summaryQuery, summaryArgs...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var threadID, participantID, source, text string
		var messagesCount, participantsCount uint
		var timestamp uint64
		if err := rows.Scan(&threadID, &messagesCount, &participantsCount, &participantID, &source, &text, &timestamp); err != nil {
			return err
		}
		thread := threadByID[threadID]
		if thread != nil {
			thread.MessagesCount = messagesCount
			thread.ParticipantsCount = participantsCount
			if participantID != "" && len(thread.ParticipantsPreviewIDs) < participantPreviewLimit {
				thread.ParticipantsPreviewIDs = append(thread.ParticipantsPreviewIDs, participantID)
			}
			thread.LastMessage = &ThreadLastMessage{From: source, Text: text, Timestamp: timestamp}
		}
	}

	return rows.Err()
}

func (db sqlitePersistence) buildMessagesQueryWithAdditionalFields(additionalSelectFields, whereAndTheRest string) string {
	allFields := db.tableUserMessagesAllFieldsJoin()
	if additionalSelectFields != "" {
		additionalSelectFields = "," + additionalSelectFields
	}
	base := fmt.Sprintf(basicMessagesSelectQuery, allFields, additionalSelectFields)
	return base + " " + whereAndTheRest
}

func (db sqlitePersistence) buildMessagesQuery(whereAndTheRest string) string {
	return db.buildMessagesQueryWithAdditionalFields("", whereAndTheRest)
}

func (db sqlitePersistence) tableUserMessagesAllFields() string {
	return userMessagesAllFields
}

const userMessagesAllFields = `id,
    		whisper_timestamp,
    		source,
    		text,
    		content_type,
    		username,
    		timestamp,
    		chat_id,
		local_chat_id,
    		message_type,
    		clock_value,
    		seen,
    		outgoing_status,
		parsed_text,
		sticker_pack,
		sticker_hash,
		image_payload,
		image_type,
		album_id,
		album_images,
		album_images_count,
		image_width,
		image_height,
		image_base64,
		audio_payload,
		audio_type,
		audio_duration_ms,
		audio_base64,
		community_id,
		mentions,
		links,
		unfurled_links,
		unfurled_status_links,
		replace_message,
		edited_at,
		deleted,
		deleted_by,
		deleted_for_me,
		rtl,
		line_count,
		response_to,
		gap_from,
		gap_to,
		contact_request_state,
		contact_verification_status,
		mentioned,
		replied,
    	discord_message_id,
		payment_requests,
		thread_id,
		starts_thread`

const userMessagesProtobufFields = `
			m1.id,
    		m1.whisper_timestamp,
			m1.clock_value,
    		m1.text,
    		m1.source,
			m1.response_to,
			COALESCE(m1.thread_id, ''),
			m1.starts_thread,
    		m1.local_chat_id,
    		m1.message_type,
    		m1.content_type,

			m1.sticker_pack,
			m1.sticker_hash,

			m1.image_payload,
			m1.image_type,

			COALESCE(m1.album_id, ""),
			COALESCE(m1.album_images_count, 0),
			COALESCE(m1.image_width, 0),
			COALESCE(m1.image_height, 0),

			m1.links,
			m1.unfurled_links,
			m1.unfurled_status_links,

			m1.payment_requests,

			pm.pinned_by,
			
			e.clock_value,
			e.source,
			e.emoji
		`

// keep the same order as in tableUserMessagesScanAllFields
func (db sqlitePersistence) tableUserMessagesAllFieldsJoin() string {
	return `m1.id,
    		m1.whisper_timestamp,
    		m1.source,
    		m1.text,
    		m1.content_type,
    		m1.username,
    		m1.timestamp,
    		m1.chat_id,
		m1.local_chat_id,
    		m1.message_type,
    		m1.clock_value,
    		m1.seen,
    		m1.outgoing_status,
		m1.parsed_text,
		pm.pinned_by,
		m1.sticker_pack,
		m1.sticker_hash,
		m1.image_payload,
		m1.image_type,
		COALESCE(m1.album_id, ""),
		COALESCE(m1.album_images_count, 0),
		COALESCE(m1.image_width, 0),
		COALESCE(m1.image_height, 0),
		COALESCE(m1.audio_duration_ms,0),
		m1.community_id,
		m1.mentions,
		m1.links,
		m1.unfurled_links,
		m1.unfurled_status_links,
		m1.payment_requests,
		m1.replace_message,
		m1.edited_at,
		m1.deleted,
		m1.deleted_by,
		m1.deleted_for_me,
		m1.rtl,
		m1.line_count,
		m1.response_to,
		m1.gap_from,
		m1.gap_to,
		m1.contact_request_state,
		m1.contact_verification_status,
		m1.mentioned,
		m1.replied,
		COALESCE(m1.discord_message_id, ""),
		m1.thread_id,
		m1.starts_thread,
    COALESCE(dm.author_id, ""),
    COALESCE(dm.type, ""),
    COALESCE(dm.timestamp, ""),
    COALESCE(dm.timestamp_edited, ""),
    COALESCE(dm.content, ""),
    COALESCE(dm.reference_message_id, ""),
    COALESCE(dm.reference_channel_id, ""),
    COALESCE(dm_author.name, ""),
    COALESCE(dm_author.discriminator, ""),
    COALESCE(dm_author.nickname, ""),
    COALESCE(dm_author.avatar_url, ""),
    COALESCE(dm_attachment.id, ""),
    COALESCE(dm_attachment.discord_message_id, ""),
    COALESCE(dm_attachment.url, ""),
    COALESCE(dm_attachment.file_name, ""),
    COALESCE(dm_attachment.content_type, ""),
		m2.source,
		m2.text,
		m2.parsed_text,
		m2.album_images,
		m2.album_images_count,
		m2.audio_duration_ms,
		m2.community_id,
		m2.id,
        m2.content_type,
        m2.deleted,
        m2.deleted_for_me,
		c.alias,
    COALESCE(m2.discord_message_id, ""),
		COALESCE(m2_dm_author.name, ""),
		COALESCE(m2_dm_author.nickname, ""),
		COALESCE(m2_dm_author.avatar_url, ""),
		COALESCE(bm.bridge_name, ""),
		COALESCE(bm.user_name, ""),
		COALESCE(bm.user_avatar, ""),
		COALESCE(bm.user_id, ""),
		COALESCE(bm.content, ""),
		COALESCE(bm.message_id, ""),
		COALESCE(bm.parent_message_id, ""),
		COALESCE(bm_response.bridge_name, ""),
		COALESCE(bm_response.user_name, ""),
		COALESCE(bm_response.user_avatar, ""),
		COALESCE(bm_response.user_id, ""),
		COALESCE(bm_response.content, "")`
}

func (db sqlitePersistence) tableUserMessagesAllFieldsCount() int {
	return strings.Count(db.tableUserMessagesAllFields(), ",") + 1
}

type scanner interface {
	Scan(dest ...interface{}) error
}

// keep the same order as in tableUserMessagesAllFieldsJoin
func (db sqlitePersistence) tableUserMessagesScanAllFields(row scanner, message *common.Message, others ...interface{}) error {
	var quotedID sql.NullString
	var ContentType sql.NullInt64
	var quotedText sql.NullString
	var quotedParsedText []byte
	var quotedAlbumImages []byte
	var quotedAlbumImagesCount sql.NullInt64
	var quotedFrom sql.NullString
	var quotedAudioDuration sql.NullInt64
	var quotedCommunityID sql.NullString
	var quotedDeleted sql.NullBool
	var quotedDeletedForMe sql.NullBool
	var serializedMentions []byte
	var serializedLinks []byte
	var serializedUnfurledLinks []byte
	var serializedUnfurledStatusLinks []byte
	var serializedPaymentRequests []byte
	var alias sql.NullString
	var communityID sql.NullString
	var gapFrom sql.NullInt64
	var gapTo sql.NullInt64
	var editedAt sql.NullInt64
	var deleted sql.NullBool
	var deletedBy sql.NullString
	var deletedForMe sql.NullBool
	var contactRequestState sql.NullInt64
	var contactVerificationState sql.NullInt64
	var pinnedBy sql.NullString
	var threadID sql.NullString

	sticker := &protobuf.StickerMessage{}
	audio := &protobuf.AudioMessage{}
	image := &protobuf.ImageMessage{}
	discordMessage := &protobuf.DiscordMessage{
		Author:      &protobuf.DiscordMessageAuthor{},
		Reference:   &protobuf.DiscordMessageReference{},
		Attachments: []*protobuf.DiscordMessageAttachment{},
	}
	bridgeMessage := &protobuf.BridgeMessage{}

	quotedBridgeMessage := &protobuf.BridgeMessage{}

	quotedDiscordMessage := &protobuf.DiscordMessage{
		Author: &protobuf.DiscordMessageAuthor{},
	}

	attachment := &protobuf.DiscordMessageAttachment{}

	args := []interface{}{
		&message.ID,
		&message.WhisperTimestamp,
		&message.From, // source in table
		&message.Text,
		&message.ContentType,
		&message.Alias,
		&message.Timestamp,
		&message.ChatId,
		&message.LocalChatID,
		&message.MessageType,
		&message.Clock,
		&message.Seen,
		&message.OutgoingStatus,
		&message.ParsedText,
		&pinnedBy,
		&sticker.Pack,
		&sticker.Hash,
		&image.Payload,
		&image.Format,
		&image.AlbumId,
		&image.AlbumImagesCount,
		&image.Width,
		&image.Height,
		&audio.DurationMs,
		&communityID,
		&serializedMentions,
		&serializedLinks,
		&serializedUnfurledLinks,
		&serializedUnfurledStatusLinks,
		&serializedPaymentRequests,
		&message.Replace,
		&editedAt,
		&deleted,
		&deletedBy,
		&deletedForMe,
		&message.RTL,
		&message.LineCount,
		&message.ResponseTo,
		&gapFrom,
		&gapTo,
		&contactRequestState,
		&contactVerificationState,
		&message.Mentioned,
		&message.Replied,
		&discordMessage.Id,
		&threadID,
		&message.StartsThread,
		&discordMessage.Author.Id,
		&discordMessage.Type,
		&discordMessage.Timestamp,
		&discordMessage.TimestampEdited,
		&discordMessage.Content,
		&discordMessage.Reference.MessageId,
		&discordMessage.Reference.ChannelId,
		&discordMessage.Author.Name,
		&discordMessage.Author.Discriminator,
		&discordMessage.Author.Nickname,
		&discordMessage.Author.AvatarUrl,
		&attachment.Id,
		&attachment.MessageId,
		&attachment.Url,
		&attachment.FileName,
		&attachment.ContentType,
		&quotedFrom,
		&quotedText,
		&quotedParsedText,
		&quotedAlbumImages,
		&quotedAlbumImagesCount,
		&quotedAudioDuration,
		&quotedCommunityID,
		&quotedID,
		&ContentType,
		&quotedDeleted,
		&quotedDeletedForMe,
		&alias,
		&quotedDiscordMessage.Id,
		&quotedDiscordMessage.Author.Name,
		&quotedDiscordMessage.Author.Nickname,
		&quotedDiscordMessage.Author.AvatarUrl,
		&bridgeMessage.BridgeName,
		&bridgeMessage.UserName,
		&bridgeMessage.UserAvatar,
		&bridgeMessage.UserID,
		&bridgeMessage.Content,
		&bridgeMessage.MessageID,
		&bridgeMessage.ParentMessageID,
		&quotedBridgeMessage.BridgeName,
		&quotedBridgeMessage.UserName,
		&quotedBridgeMessage.UserAvatar,
		&quotedBridgeMessage.UserID,
		&quotedBridgeMessage.Content,
	}
	err := row.Scan(append(args, others...)...)
	if err != nil {
		return err
	}

	if editedAt.Valid {
		message.EditedAt = uint64(editedAt.Int64)
	}

	if deleted.Valid {
		message.Deleted = deleted.Bool
	}

	if deletedBy.Valid {
		message.DeletedBy = deletedBy.String
	}

	if deletedForMe.Valid {
		message.DeletedForMe = deletedForMe.Bool
	}

	if contactRequestState.Valid {
		message.ContactRequestState = common.ContactRequestState(contactRequestState.Int64)
	}

	if contactVerificationState.Valid {
		message.ContactVerificationState = common.ContactVerificationState(contactVerificationState.Int64)
	}

	if pinnedBy.Valid {
		message.PinnedBy = pinnedBy.String
	}

	if threadID.Valid {
		message.ThreadId = &threadID.String
	} else {
		message.ThreadId = nil
	}

	if quotedText.Valid && !common.IsSystemMessageContentType(protobuf.ChatMessage_ContentType(ContentType.Int64)) {
		if quotedDeleted.Bool || quotedDeletedForMe.Bool {
			message.QuotedMessage = &common.QuotedMessage{
				ID:           quotedID.String,
				From:         quotedFrom.String,
				Deleted:      quotedDeleted.Bool,
				DeletedForMe: quotedDeletedForMe.Bool,
			}
		} else {
			message.QuotedMessage = &common.QuotedMessage{
				ID:               quotedID.String,
				ContentType:      ContentType.Int64,
				From:             quotedFrom.String,
				Text:             quotedText.String,
				ParsedText:       quotedParsedText,
				AlbumImages:      quotedAlbumImages,
				AlbumImagesCount: quotedAlbumImagesCount.Int64,
				CommunityID:      quotedCommunityID.String,
				Deleted:          quotedDeleted.Bool,
			}
			if message.QuotedMessage.ContentType == int64(protobuf.ChatMessage_DISCORD_MESSAGE) {
				message.QuotedMessage.DiscordMessage = quotedDiscordMessage
			}
			if message.QuotedMessage.ContentType == int64(protobuf.ChatMessage_BRIDGE_MESSAGE) {
				message.QuotedMessage.BridgeMessage = quotedBridgeMessage
			}
		}
	} else {
		message.Replied = false
	}
	message.Alias = alias.String

	if gapFrom.Valid && gapTo.Valid {
		message.GapParameters = &common.GapParameters{
			From: uint32(gapFrom.Int64),
			To:   uint32(gapTo.Int64),
		}
	}

	if communityID.Valid {
		message.CommunityID = communityID.String
	}

	if serializedMentions != nil {
		err := json.Unmarshal(serializedMentions, &message.Mentions)
		if err != nil {
			return err
		}
	}

	if serializedLinks != nil {
		err := json.Unmarshal(serializedLinks, &message.Links)
		if err != nil {
			return err
		}
	}

	if serializedUnfurledLinks != nil {
		err = json.Unmarshal(serializedUnfurledLinks, &message.UnfurledLinks)
		if err != nil {
			return err
		}
	}

	if serializedUnfurledStatusLinks != nil {
		// use proto.Marshal, because json.Marshal doesn't support `oneof` fields
		var links protobuf.UnfurledStatusLinks
		err = proto.Unmarshal(serializedUnfurledStatusLinks, &links)
		if err != nil {
			return err
		}
		message.UnfurledStatusLinks = &links
	}

	if serializedPaymentRequests != nil {
		err := json.Unmarshal(serializedPaymentRequests, &message.PaymentRequests)
		if err != nil {
			return err
		}
	}

	if attachment.Id != "" {
		discordMessage.Attachments = append(discordMessage.Attachments, attachment)
	}

	switch message.ContentType {
	case protobuf.ChatMessage_STICKER:
		message.Payload = &protobuf.ChatMessage_Sticker{Sticker: sticker}

	case protobuf.ChatMessage_AUDIO:
		message.Payload = &protobuf.ChatMessage_Audio{Audio: audio}

	case protobuf.ChatMessage_IMAGE:
		message.Payload = &protobuf.ChatMessage_Image{Image: image}

	case protobuf.ChatMessage_DISCORD_MESSAGE:
		message.Payload = &protobuf.ChatMessage_DiscordMessage{
			DiscordMessage: discordMessage,
		}

	case protobuf.ChatMessage_BRIDGE_MESSAGE:
		message.Payload = &protobuf.ChatMessage_BridgeMessage{
			BridgeMessage: bridgeMessage,
		}
	}

	return nil
}

func (db sqlitePersistence) tableUserMessagesAllValues(message *common.Message) ([]interface{}, error) {
	var gapFrom, gapTo uint32

	var albumImages []byte
	if message.QuotedMessage != nil {
		albumImages = []byte(message.QuotedMessage.AlbumImages)
	}

	sticker := message.GetSticker()
	if sticker == nil {
		sticker = &protobuf.StickerMessage{}
	}

	image := message.GetImage()
	if image == nil {
		image = &protobuf.ImageMessage{}
	}

	audio := message.GetAudio()
	if audio == nil {
		audio = &protobuf.AudioMessage{}
	}

	discordMessage := message.GetDiscordMessage()
	if discordMessage == nil {
		discordMessage = &protobuf.DiscordMessage{
			Author:      &protobuf.DiscordMessageAuthor{},
			Reference:   &protobuf.DiscordMessageReference{},
			Attachments: make([]*protobuf.DiscordMessageAttachment, 0),
		}
	}

	if message.GapParameters != nil {
		gapFrom = message.GapParameters.From
		gapTo = message.GapParameters.To
	}

	var serializedMentions []byte
	var err error
	if len(message.Mentions) != 0 {
		serializedMentions, err = json.Marshal(message.Mentions)
		if err != nil {
			return nil, err
		}
	}

	var serializedLinks []byte
	if len(message.Links) != 0 {
		serializedLinks, err = json.Marshal(message.Links)
		if err != nil {
			return nil, err
		}
	}

	var serializedUnfurledLinks []byte
	if links := message.GetUnfurledLinks(); links != nil {
		serializedUnfurledLinks, err = json.Marshal(links)
		if err != nil {
			return nil, err
		}
	}

	var serializedUnfurledStatusLinks []byte
	if links := message.GetUnfurledStatusLinks(); links != nil {
		// use proto.Marshal, because json.Marshal doesn't support `oneof` fields
		serializedUnfurledStatusLinks, err = proto.Marshal(links)
		if err != nil {
			return nil, err
		}
	}

	var serializedPaymentRequests []byte
	if len(message.PaymentRequests) != 0 {
		serializedPaymentRequests, err = json.Marshal(message.PaymentRequests)
		if err != nil {
			return nil, err
		}
	}

	var serializedThreadID interface{}
	if message.ThreadId != nil {
		serializedThreadID = message.GetThreadId()
	}

	return []interface{}{
		message.ID,
		message.WhisperTimestamp,
		message.From, // source in table
		message.Text,
		message.ContentType,
		message.Alias,
		message.Timestamp,
		message.ChatId,
		message.LocalChatID,
		message.MessageType,
		message.Clock,
		message.Seen,
		message.OutgoingStatus,
		message.ParsedText,
		sticker.Pack,
		sticker.Hash,
		image.Payload,
		image.Format,
		image.AlbumId,
		albumImages,
		image.AlbumImagesCount,
		image.Width,
		image.Height,
		message.Base64Image,
		audio.Payload,
		audio.Type,
		audio.DurationMs,
		message.Base64Audio,
		message.CommunityID,
		serializedMentions,
		serializedLinks,
		serializedUnfurledLinks,
		serializedUnfurledStatusLinks,
		message.Replace,
		int64(message.EditedAt),
		message.Deleted,
		message.DeletedBy,
		message.DeletedForMe,
		message.RTL,
		message.LineCount,
		message.ResponseTo,
		gapFrom,
		gapTo,
		message.ContactRequestState,
		message.ContactVerificationState,
		message.Mentioned,
		message.Replied,
		discordMessage.Id,
		serializedPaymentRequests,
		serializedThreadID,
		message.GetStartsThread(),
	}, nil
}

func (db sqlitePersistence) messageByID(tx *sql.Tx, id string) (*common.Message, error) {
	var err error
	if tx == nil {
		tx, err = db.db.BeginTx(context.Background(), &sql.TxOptions{})
		if err != nil {
			return nil, err
		}
		defer func() {
			if err == nil {
				err = tx.Commit()
				return
			}
			// don't shadow original error
			_ = tx.Rollback()
		}()
	}

	query := db.buildMessagesQuery("WHERE m1.id = ?")
	rows, err := tx.Query(query, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return getMessageFromScanRows(db, rows)
}

func (db sqlitePersistence) visibleMessageByID(chatID, id string) (*common.Message, error) {
	query := db.buildMessagesQuery("WHERE m1.id = ? AND m1.local_chat_id = ? AND NOT(m1.hide)")
	rows, err := db.db.Query(query, id, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return getMessageFromScanRows(db, rows)
}

func (db sqlitePersistence) visibleThreadRootsByAlbumIDs(chatID string, albumIDs []string) ([]*common.Message, error) {
	if len(albumIDs) == 0 {
		return nil, nil
	}
	args := make([]interface{}, 0, len(albumIDs)+1)
	args = append(args, chatID)
	for _, albumID := range albumIDs {
		args = append(args, albumID)
	}
	where := sqlutil.In(`WHERE m1.local_chat_id = ? AND m1.album_id IN (%s)
		AND m1.starts_thread AND NOT(m1.hide) AND NOT(m1.deleted) AND NOT(m1.deleted_for_me)
		AND COALESCE(m1.thread_id, '') = ''
		AND EXISTS (SELECT 1 FROM threads t WHERE t.chat_id = m1.local_chat_id AND t.parent_message_id = m1.id)`, len(albumIDs))
	rows, err := db.db.Query(db.buildMessagesQuery(where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return getMessagesFromScanRows(db, rows, false)
}

func (db sqlitePersistence) albumMessages(chatID, albumID string) ([]*common.Message, error) {
	return db.queryAlbumMessages(chatID, albumID, false)
}

func (db sqlitePersistence) queryAlbumMessages(chatID, albumID string, visibleOnly bool) ([]*common.Message, error) {
	if albumID == "" {
		return nil, nil
	}
	where := "WHERE m1.album_id = ? AND m1.local_chat_id = ?"
	if visibleOnly {
		where += " AND NOT(m1.hide)"
	}
	query := db.buildMessagesQuery(where)
	rows, err := db.db.Query(query, albumID, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return getMessagesFromScanRows(db, rows, false)
}

func (db sqlitePersistence) MessageByID(id string) (*common.Message, error) {
	return db.messageByID(nil, id)
}

func (db sqlitePersistence) replyTarget(chatID, id string) (*common.Message, error) {
	if id == "" {
		return nil, nil
	}
	target, err := db.MessageByID(id)
	if errors.Is(err, common.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !target.CanBeReplyTargetIn(chatID) {
		return nil, nil
	}
	return target, nil
}

func (db sqlitePersistence) AlbumMessages(chatID, albumID string) ([]*common.Message, error) {
	return db.albumMessages(chatID, albumID)
}

func (db sqlitePersistence) MessagesExist(ids []string) (map[string]bool, error) {
	result := make(map[string]bool)
	if len(ids) == 0 {
		return result, nil
	}

	idsArgs := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		idsArgs = append(idsArgs, id)
	}

	query := sqlutil.In("SELECT id FROM user_messages WHERE id IN (%s)", len(ids))
	rows, err := db.db.Query(query, idsArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		err := rows.Scan(&id)
		if err != nil {
			return nil, err
		}
		result[id] = true
	}

	return result, nil
}

func (db sqlitePersistence) MessagesByIDs(ids []string) ([]*common.Message, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	// A repeated ID in two chunks would return its message twice.
	seen := make(map[string]struct{}, len(ids))
	uniqueIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	ids = uniqueIDs

	// SQLite caps the number of bound parameters per statement.
	const maxSQLiteHostParameters = 999
	var messages []*common.Message
	for start := 0; start < len(ids); start += maxSQLiteHostParameters {
		end := min(start+maxSQLiteHostParameters, len(ids))
		chunk, err := db.messagesByIDsChunk(ids[start:end])
		if err != nil {
			return nil, err
		}
		messages = append(messages, chunk...)
	}
	return messages, nil
}

func (db sqlitePersistence) messagesByIDsChunk(ids []string) ([]*common.Message, error) {
	idsArgs := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		idsArgs = append(idsArgs, id)
	}

	where := sqlutil.In("WHERE NOT(m1.hide) AND m1.id IN (%s)", len(ids))
	query := db.buildMessagesQuery(where)
	rows, err := db.db.Query(query, idsArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return getMessagesFromScanRows(db, rows, false)
}

func (db sqlitePersistence) MessagesByResponseTo(responseTo string) ([]*common.Message, error) {
	where := "WHERE m1.response_to = ? AND m2.id IS NOT NULL"
	query := db.buildMessagesQuery(where)
	rows, err := db.db.Query(query, responseTo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return getMessagesFromScanRows(db, rows, false)
}

func (db sqlitePersistence) threadNameFromParent(tx *sql.Tx, threadID string) string {
	parentMessage, err := db.messageByID(tx, threadID)
	if err != nil {
		return ""
	}

	name, _ := common.NormalizeThreadName(parentMessage.Text, true)
	return name
}

// threadNameFromParentByID resolves the thread name from a stored parent message
// without requiring a transaction. Returns empty string when the parent is absent.
func (db sqlitePersistence) threadNameFromParentByID(parentMessageID string) string {
	msg, err := db.MessageByID(parentMessageID)
	if err != nil {
		return ""
	}

	name, _ := common.NormalizeThreadName(msg.Text, true)
	return name
}

// upsertThread creates a thread if needed. activityAt is the initial activity
// time, reconciled with stored replies; existing threads keep theirs.
func (db sqlitePersistence) upsertThread(tx *sql.Tx, threadID, chatID, parentMessageID, name string, activityAt uint64) error {
	return db.upsertThreadWithCreatorPending(tx, threadID, chatID, parentMessageID, name, false, activityAt)
}

// upsertPendingCreatorThread creates a thread whose creation metadata is still
// expected, so the first valid creation metadata may claim it.
func (db sqlitePersistence) upsertPendingCreatorThread(tx *sql.Tx, threadID, chatID, parentMessageID, name string, activityAt uint64) error {
	return db.upsertThreadWithCreatorPending(tx, threadID, chatID, parentMessageID, name, true, activityAt)
}

func (db sqlitePersistence) upsertThreadWithCreatorPending(tx *sql.Tx, threadID, chatID, parentMessageID, name string, creatorPending bool, activityAt uint64) error {
	if threadID == "" || chatID == "" {
		return nil
	}

	if parentMessageID == "" {
		parentMessageID = threadID
	}

	var existingName string
	err := tx.QueryRow(`SELECT name FROM threads WHERE thread_id = ? AND chat_id = ?`, threadID, chatID).Scan(&existingName)
	switch {
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, common.ErrRecordNotFound):
		replyActivity, err := db.storedThreadActivity(tx, chatID, threadID, "")
		if err != nil {
			return err
		}
		activityAt = max(db.threadActivityAt(activityAt), replyActivity)
		_, err = tx.Exec(`INSERT INTO threads(thread_id, chat_id, parent_message_id, name, creator_pending, last_activity_at) VALUES (?, ?, ?, ?, ?, ?)`, threadID, chatID, parentMessageID, name, creatorPending, activityAt)
		if err != nil {
			return err
		}
		return db.cascadeThreadFromDeletedParent(tx, chatID, parentMessageID)
	case err != nil:
		return err
	}

	if existingName == "" && name != "" {
		_, err = tx.Exec(`UPDATE threads SET name = ? WHERE thread_id = ? AND chat_id = ?`, name, threadID, chatID)
		if err != nil {
			return err
		}
	}

	return db.cascadeThreadFromDeletedParent(tx, chatID, parentMessageID)
}

// storedThreadActivity returns bounded activity from visible replies and,
// when supplied, the parent message. Zero means no known message time.
func (db sqlitePersistence) storedThreadActivity(tx *sql.Tx, chatID, threadID, parentMessageID string) (uint64, error) {
	var activity sql.NullInt64
	err := tx.QueryRow(`SELECT MAX(COALESCE(NULLIF(timestamp, 0), whisper_timestamp))
		FROM user_messages
		WHERE local_chat_id = ? AND (thread_id = ? OR (? <> '' AND id = ?))
			AND NOT deleted AND NOT deleted_for_me`,
		chatID, threadID, parentMessageID, parentMessageID).Scan(&activity)
	if err != nil {
		return 0, err
	}
	if !activity.Valid || activity.Int64 <= 0 {
		return 0, nil
	}
	return db.threadActivityAt(uint64(activity.Int64)), nil
}

func (db sqlitePersistence) setThreadCreator(tx *sql.Tx, threadID, chatID, creatorID string) error {
	if creatorID == "" {
		return nil
	}
	_, err := tx.Exec(
		`UPDATE threads SET creator_id = ?, creator_pending = FALSE WHERE thread_id = ? AND chat_id = ? AND creator_id = ''`,
		creatorID, threadID, chatID,
	)
	return err
}

// ClaimPendingThreadCreator sets the creator of a thread that was created
// before its creation metadata arrived. Only the first claim succeeds, and
// legacy creator-unknown threads can never be claimed.
func (db sqlitePersistence) ClaimPendingThreadCreator(chatID, threadID, creatorID string) (bool, error) {
	if creatorID == "" {
		return false, nil
	}
	result, err := db.db.Exec(
		`UPDATE threads SET creator_id = ?, creator_pending = FALSE
		 WHERE thread_id = ? AND chat_id = ? AND creator_id = '' AND creator_pending`,
		creatorID, threadID, chatID,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// UpsertPendingCreatorThread creates a thread whose creator is not known yet
// but whose creation metadata is expected to arrive later.
func (db sqlitePersistence) UpsertPendingCreatorThread(threadID, chatID, parentMessageID, name string) error {
	return db.UpsertPendingCreatorThreadAt(threadID, chatID, parentMessageID, name, 0)
}

// UpsertPendingCreatorThreadAt is UpsertPendingCreatorThread with the initial
// activity time of a new thread (see threadActivityAt).
func (db sqlitePersistence) UpsertPendingCreatorThreadAt(threadID, chatID, parentMessageID, name string, activityAt uint64) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}()
	return db.upsertPendingCreatorThread(tx, threadID, chatID, parentMessageID, name, activityAt)
}

func (db sqlitePersistence) SetThreadCreator(threadID, chatID, creatorID string) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}()
	return db.setThreadCreator(tx, threadID, chatID, creatorID)
}

// ClaimThreadStartNotification reports whether message is the earliest message
// from someone else in a thread started on ownID's message by someone else,
// and records it so the parent author is notified only once per thread.
// It returns the thread's stored parent message ID when claimed. Threads whose
// creator is unknown are skipped, since the parent author may have created them.
func (db sqlitePersistence) ClaimThreadStartNotification(message *common.Message, ownID string) (string, bool, error) {
	return claimThreadStartNotification(db.db, message, ownID)
}

func (db sqlitePersistence) ClaimThreadStartNotificationAndSave(message *common.Message, ownID string, notification *ActivityCenterNotification) (bool, error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	_, claimed, err := claimThreadStartNotification(tx, message, ownID)
	if err != nil || !claimed {
		return claimed, err
	}
	if _, err := db.saveActivityCenterNotification(tx, notification, true); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

type threadStartNotificationQueryer interface {
	QueryRow(query string, args ...interface{}) *sql.Row
}

func claimThreadStartNotification(queryer threadStartNotificationQueryer, message *common.Message, ownID string) (string, bool, error) {
	var parentMessageID string
	err := queryer.QueryRow(`UPDATE threads SET parent_author_notified = TRUE
		WHERE thread_id = ? AND chat_id = ? AND NOT parent_author_notified AND NOT deleted
			AND NOT creator_pending AND creator_id NOT IN ('', ?)
			AND EXISTS (
				SELECT 1 FROM user_messages parent
				WHERE parent.id = threads.parent_message_id AND parent.local_chat_id = threads.chat_id
					AND parent.source = ? AND NOT parent.deleted AND NOT parent.deleted_for_me)
			AND NOT EXISTS (
				SELECT 1 FROM user_messages earlier
				WHERE earlier.thread_id = threads.thread_id AND earlier.local_chat_id = threads.chat_id
					AND earlier.source != ? AND earlier.id != ?
					AND (earlier.clock_value < ? OR (earlier.clock_value = ? AND earlier.id < ?)))
		RETURNING parent_message_id`,
		message.GetThreadId(), message.LocalChatID, ownID, ownID, ownID, message.ID,
		message.Clock, message.Clock, message.ID).Scan(&parentMessageID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, common.ErrRecordNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return parentMessageID, true, nil
}

func (db sqlitePersistence) unnotifiedThreadIDsByParent(chatID, parentMessageID, ownID string) ([]string, error) {
	rows, err := db.db.Query(`SELECT thread_id FROM threads
		WHERE chat_id = ? AND parent_message_id = ? AND NOT parent_author_notified
			AND NOT deleted AND NOT creator_pending AND creator_id NOT IN ('', ?)`,
		chatID, parentMessageID, ownID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var threadIDs []string
	for rows.Next() {
		var threadID string
		if err := rows.Scan(&threadID); err != nil {
			return nil, err
		}
		threadIDs = append(threadIDs, threadID)
	}
	return threadIDs, rows.Err()
}

// EarliestThreadMessageIDFromOthers returns the ID of the earliest message in
// a thread that was not sent by ownID, in the order ClaimThreadStartNotification uses.
func (db sqlitePersistence) EarliestThreadMessageIDFromOthers(chatID, threadID, ownID string) (string, error) {
	var id string
	err := db.db.QueryRow(`SELECT id FROM user_messages
		WHERE local_chat_id = ? AND thread_id = ? AND source != ?
		ORDER BY clock_value, id LIMIT 1`, chatID, threadID, ownID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, common.ErrRecordNotFound) {
		return "", nil
	}
	return id, err
}

func (db sqlitePersistence) UpdateThreadMetadata(chatID, threadID, name string, clock uint64) (bool, error) {
	result, err := db.db.Exec(
		`UPDATE threads SET name = ?, metadata_clock = ?
		 WHERE thread_id = ? AND chat_id = ?
		 AND NOT deleted AND (metadata_clock < ? OR (metadata_clock = ? AND name < ?))`,
		name, clock, threadID, chatID, clock, clock, name,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// PendingThreadMetadata is a rename or deletion received before the thread's
// creation metadata, so it could not be authorized yet.
type PendingThreadMetadata struct {
	Deleted      bool
	DeletedAt    uint64
	ChatID       string
	ThreadID     string
	SignerPubKey []byte
	Name         string
	Clock        uint64
	// ReceivedAt is the local time in milliseconds the rename was buffered.
	ReceivedAt uint64
}

// PendingThreadMetadataLimits bounds the pending_thread_metadata table.
type PendingThreadMetadataLimits struct {
	// MaxPerSigner is the maximum number of distinct threads a signer may
	// have pending renames for in a single chat.
	MaxPerSigner int
	// MaxPerChat is the maximum number of pending renames in a single chat.
	MaxPerChat int
	// ExpireBefore removes pending renames received before this time (ms).
	ExpireBefore uint64
}

// SavePendingThreadMetadata buffers an operation per signer. Deletion takes
// precedence over renames; otherwise the latest clock wins.
// Expired rows are pruned first. Updating an already buffered (chat, thread, signer)
// row is always allowed; new rows are dropped once a quota is reached, so existing
// buffered operations cannot be evicted. It returns whether the operation was stored.
func (db sqlitePersistence) SavePendingThreadMetadata(pending *PendingThreadMetadata, limits PendingThreadMetadataLimits) (stored bool, err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		_ = tx.Rollback()
	}()

	if _, err = tx.Exec(`DELETE FROM pending_thread_metadata WHERE received_at < ?`, limits.ExpireBefore); err != nil {
		return false, err
	}

	var exists bool
	err = tx.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM pending_thread_metadata WHERE chat_id = ? AND thread_id = ? AND signer_pubkey = ?)`,
		pending.ChatID, pending.ThreadID, pending.SignerPubKey,
	).Scan(&exists)
	if err != nil {
		return false, err
	}

	if !exists {
		var signerCount, chatCount int
		err = tx.QueryRow(
			`SELECT COUNT(*) FROM pending_thread_metadata WHERE chat_id = ? AND signer_pubkey = ?`,
			pending.ChatID, pending.SignerPubKey,
		).Scan(&signerCount)
		if err != nil {
			return false, err
		}
		if signerCount >= limits.MaxPerSigner {
			return false, nil
		}
		err = tx.QueryRow(`SELECT COUNT(*) FROM pending_thread_metadata WHERE chat_id = ?`, pending.ChatID).Scan(&chatCount)
		if err != nil {
			return false, err
		}
		if chatCount >= limits.MaxPerChat {
			return false, nil
		}
	}

	_, err = tx.Exec(
		`INSERT INTO pending_thread_metadata(chat_id, thread_id, signer_pubkey, name, clock, received_at, deleted, deleted_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(chat_id, thread_id, signer_pubkey) DO UPDATE SET name = excluded.name, clock = excluded.clock, received_at = excluded.received_at, deleted = excluded.deleted, deleted_at = excluded.deleted_at
		 WHERE (excluded.deleted AND NOT pending_thread_metadata.deleted) OR (excluded.deleted = pending_thread_metadata.deleted AND (excluded.clock > pending_thread_metadata.clock
		 OR (excluded.clock = pending_thread_metadata.clock AND excluded.name < pending_thread_metadata.name)))`,
		pending.ChatID, pending.ThreadID, pending.SignerPubKey, pending.Name, pending.Clock, pending.ReceivedAt, pending.Deleted, pending.DeletedAt,
	)
	if err != nil {
		return false, err
	}
	return true, nil
}

func (db sqlitePersistence) PendingThreadMetadata(chatID, threadID string) ([]*PendingThreadMetadata, error) {
	rows, err := db.db.Query(
		`SELECT chat_id, thread_id, signer_pubkey, name, clock, received_at, deleted, deleted_at FROM pending_thread_metadata
		 WHERE chat_id = ? AND thread_id = ? ORDER BY clock`,
		chatID, threadID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*PendingThreadMetadata
	for rows.Next() {
		pending := &PendingThreadMetadata{}
		if err := rows.Scan(&pending.ChatID, &pending.ThreadID, &pending.SignerPubKey, &pending.Name, &pending.Clock, &pending.ReceivedAt, &pending.Deleted, &pending.DeletedAt); err != nil {
			return nil, err
		}
		result = append(result, pending)
	}
	return result, rows.Err()
}

func (db sqlitePersistence) DeletePendingThreadMetadata(chatID, threadID string) error {
	_, err := db.db.Exec(`DELETE FROM pending_thread_metadata WHERE chat_id = ? AND thread_id = ?`, chatID, threadID)
	return err
}

func (db sqlitePersistence) updateThreadNameFromParentIfNeeded(tx *sql.Tx, threadID, chatID, parentText string) error {
	if threadID == "" || chatID == "" {
		return nil
	}

	var hasUnnamedThread bool
	err := tx.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM threads WHERE thread_id = ? AND chat_id = ? AND name = ?)`,
		threadID,
		chatID,
		"",
	).Scan(&hasUnnamedThread)
	if err != nil || !hasUnnamedThread {
		return err
	}

	name, _ := common.NormalizeThreadName(parentText, true)
	_, err = tx.Exec(
		`UPDATE threads SET name = ? WHERE thread_id = ? AND chat_id = ? AND name = ?`,
		name,
		threadID,
		chatID,
		"",
	)
	return err
}

func (db sqlitePersistence) UpsertThread(threadID string, chatID string, parentMessageID string, name string) error {
	return db.UpsertThreadAt(threadID, chatID, parentMessageID, name, 0)
}

// UpsertThreadAt is UpsertThread with the initial activity time of a new
// thread (see threadActivityAt).
func (db sqlitePersistence) UpsertThreadAt(threadID, chatID, parentMessageID, name string, activityAt uint64) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return err
	}

	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}

		_ = tx.Rollback()
	}()

	return db.upsertThread(tx, threadID, chatID, parentMessageID, name, activityAt)
}

// TouchThreadActivity records activity in a thread. Activity never moves
// backwards and is capped at the current time.
func (db sqlitePersistence) TouchThreadActivity(chatID, threadID string, at uint64) error {
	at = db.threadActivityAt(at)
	_, err := db.db.Exec(
		`UPDATE threads SET last_activity_at = ? WHERE chat_id = ? AND thread_id = ? AND last_activity_at < ?`,
		at, chatID, threadID, at,
	)
	return err
}

// ThreadsInactiveBetween returns threads whose last activity is in [from, to).
func (db sqlitePersistence) ThreadsInactiveBetween(from, to uint64) ([]threadIdentity, error) {
	rows, err := db.db.Query(
		`SELECT chat_id, thread_id FROM threads WHERE last_activity_at >= ? AND last_activity_at < ? ORDER BY chat_id, thread_id`,
		from, to,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var identities []threadIdentity
	for rows.Next() {
		var identity threadIdentity
		if err := rows.Scan(&identity.chatID, &identity.threadID); err != nil {
			return nil, err
		}
		identities = append(identities, identity)
	}
	return identities, rows.Err()
}

func (db sqlitePersistence) AllThreadsForBackup() ([]*protobuf.BackedUpThread, error) {
	rows, err := db.db.Query(`SELECT thread_id, chat_id, parent_message_id, name, read_messages_at_clock_value, creator_id, metadata_clock, creator_pending, deleted, deleted_clock, deleted_by, deleted_at, last_activity_at, followed, followed_clock
		FROM threads ORDER BY chat_id, thread_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	threads := make([]*protobuf.BackedUpThread, 0)
	for rows.Next() {
		thread := &protobuf.BackedUpThread{}
		if err := rows.Scan(&thread.ThreadId, &thread.ChatId, &thread.ParentMessageId, &thread.Name, &thread.ReadMessagesAtClockValue, &thread.CreatorId, &thread.MetadataClock, &thread.CreatorPending, &thread.Deleted, &thread.DeletedClock, &thread.DeletedBy, &thread.DeletedAt, &thread.LastActivityAt, &thread.Followed, &thread.FollowedClock); err != nil {
			return nil, err
		}
		threads = append(threads, thread)
	}
	return threads, rows.Err()
}

func (db sqlitePersistence) SaveBackedUpThreads(threads []*protobuf.BackedUpThread) (err error) {
	if len(threads) == 0 {
		return nil
	}

	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	for _, thread := range threads {
		if thread == nil || thread.ThreadId == "" || thread.ChatId == "" {
			return errors.New("backed up thread requires thread ID and chat ID")
		}

		var chatID string
		err = tx.QueryRow(`SELECT chat_id FROM threads WHERE thread_id = ?`, thread.ThreadId).Scan(&chatID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && chatID != thread.ChatId {
			return fmt.Errorf("backed up thread %s belongs to a different chat", thread.ThreadId)
		}
		isNewThread := errors.Is(err, sql.ErrNoRows)

		creatorPending := thread.CreatorPending && thread.CreatorId == ""
		err = db.upsertThreadWithCreatorPending(tx, thread.ThreadId, thread.ChatId, thread.ParentMessageId, thread.Name, creatorPending, thread.LastActivityAt)
		if err != nil {
			return err
		}
		// SQLite evaluates every SET expression against the pre-update row.
		_, err = tx.Exec(`UPDATE threads
			SET parent_message_id = CASE WHEN parent_message_id = '' THEN ? ELSE parent_message_id END,
				read_messages_at_clock_value = MAX(read_messages_at_clock_value, ?),
				creator_id = CASE WHEN creator_id = '' THEN ? ELSE creator_id END,
				creator_pending = CASE WHEN creator_id <> '' OR ? <> '' THEN FALSE ELSE creator_pending OR ? END,
				name = CASE WHEN metadata_clock < ? OR (metadata_clock = ? AND name < ?) THEN ? ELSE name END,
				metadata_clock = MAX(metadata_clock, ?)
			WHERE thread_id = ? AND chat_id = ?`,
			thread.ParentMessageId, thread.ReadMessagesAtClockValue, thread.CreatorId,
			thread.CreatorId, creatorPending,
			thread.MetadataClock, thread.MetadataClock, thread.Name, thread.Name, thread.MetadataClock, thread.ThreadId, thread.ChatId)
		if err != nil {
			return err
		}
		activityAt := thread.LastActivityAt
		if activityAt == 0 {
			// Legacy backups lack activity metadata. Only these backups derive
			// activity from messages, including replies restored into existing threads.
			var parentMessageID string
			err = tx.QueryRow(`SELECT parent_message_id FROM threads WHERE thread_id = ? AND chat_id = ?`,
				thread.ThreadId, thread.ChatId).Scan(&parentMessageID)
			if err != nil {
				return err
			}
			activityAt, err = db.storedThreadActivity(tx, thread.ChatId, thread.ThreadId, parentMessageID)
			if err != nil {
				return err
			}
		}
		if activityAt > 0 {
			activityAt = db.threadActivityAt(activityAt)
			_, err = tx.Exec(`UPDATE threads SET last_activity_at = MAX(CASE WHEN ? THEN 0 ELSE last_activity_at END, ?)
				WHERE thread_id = ? AND chat_id = ?`, isNewThread, activityAt, thread.ThreadId, thread.ChatId)
			if err != nil {
				return err
			}
		}
		if thread.Followed || thread.FollowedClock > 0 {
			if err = db.mergeThreadFollowed(tx, thread.ChatId, thread.ThreadId, thread.Followed, thread.FollowedClock); err != nil {
				return err
			}
		}
		if thread.Deleted {
			if err = db.softDeleteThread(tx, thread.ChatId, thread.ThreadId, thread.DeletedClock, thread.DeletedBy, thread.DeletedAt); err != nil {
				return err
			}
		}
	}
	return nil
}

type threadIdentity struct {
	chatID   string
	threadID string
}

const threadMetadataSelect = `
		SELECT
			threads.thread_id,
			threads.chat_id,
			threads.parent_message_id,
			threads.name,
			threads.creator_id,
			threads.muted,
			threads.muted_till,
			threads.creator_pending,
			threads.deleted, threads.deleted_clock, threads.deleted_by, threads.deleted_at,
			threads.read_messages_at_clock_value,
			threads.last_activity_at,
			threads.followed, threads.followed_clock,
			(SELECT COUNT(1) FROM user_messages WHERE local_chat_id = threads.chat_id AND thread_id = threads.thread_id AND seen = 0 AND NOT(hide) AND NOT(deleted) AND NOT(deleted_for_me)),
			(SELECT COUNT(1) FROM user_messages WHERE local_chat_id = threads.chat_id AND thread_id = threads.thread_id AND seen = 0 AND NOT(hide) AND NOT(deleted) AND NOT(deleted_for_me) AND (mentioned OR replied OR (chats.type = ? AND NOT(threads.muted))))
		FROM threads
		LEFT JOIN chats ON chats.id = threads.chat_id
		`

// scanThreadMetadata must stay in sync with threadMetadataSelect.
func scanThreadMetadata(row scanner, thread *Thread) error {
	var muteTill sql.NullTime
	err := row.Scan(
		&thread.ThreadID,
		&thread.ChatID,
		&thread.ParentMessageID,
		&thread.Name,
		&thread.CreatorID,
		&thread.Muted,
		&muteTill,
		&thread.CreatorPending,
		&thread.Deleted, &thread.DeletedClock, &thread.DeletedBy, &thread.DeletedAt,
		&thread.ReadMessagesAtClockValue,
		&thread.LastActivityAt,
		&thread.Followed, &thread.FollowedClock,
		&thread.UnviewedMessagesCount,
		&thread.UnviewedMentionsCount,
	)
	if err == nil && muteTill.Valid {
		thread.MuteTill = muteTill.Time
	}
	return err
}

func (db sqlitePersistence) threadsWithSummariesByIDs(identities []threadIdentity) ([]*Thread, error) {
	if len(identities) == 0 {
		return []*Thread{}, nil
	}
	return db.readThreadsWithSummaries(defaultThreadParticipantPreviewLimit,
		func(queryer threadSummaryQuerier) ([]*Thread, error) {
			return db.threadsByIDs(queryer, identities)
		})
}

// threadsByIDs loads a bounded set of exact chat/thread pairs in input order.
// Missing pairs are errors, just as they are for ThreadByID.
func (db sqlitePersistence) threadsByIDs(queryer threadSummaryQuerier, identities []threadIdentity) ([]*Thread, error) {
	if len(identities) == 0 {
		return []*Thread{}, nil
	}

	args := make([]interface{}, 0, 1+2*len(identities))
	for _, identity := range identities {
		args = append(args, identity.chatID, identity.threadID)
	}
	args = append(args, ChatTypeOneToOne)
	// nolint: gosec
	query := fmt.Sprintf(`WITH requested(chat_id, thread_id) AS (VALUES %s)`,
		strings.TrimSuffix(strings.Repeat("(?, ?),", len(identities)), ",")) +
		threadMetadataSelect + `
		JOIN requested ON requested.chat_id = threads.chat_id AND requested.thread_id = threads.thread_id`
	rows, err := queryer.QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := make(map[threadIdentity]*Thread, len(identities))
	for rows.Next() {
		thread := &Thread{}
		if err := scanThreadMetadata(rows, thread); err != nil {
			return nil, err
		}
		byID[threadIdentity{chatID: thread.ChatID, threadID: thread.ThreadID}] = thread
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	threads := make([]*Thread, 0, len(identities))
	for _, identity := range identities {
		thread, ok := byID[identity]
		if !ok {
			return nil, common.ErrRecordNotFound
		}
		threads = append(threads, thread)
	}
	db.applyThreadArchiveState(threads...)
	return threads, nil
}

func (db sqlitePersistence) ThreadByID(chatID string, threadID string) (*Thread, error) {
	return db.threadByID(db.db, chatID, threadID)
}

// ThreadRootChatID requires a visible root message bound to the stored thread's
// chat. Received metadata alone must not establish a shared link's destination.
func (db sqlitePersistence) ThreadRootChatID(threadID string) (string, error) {
	var chatID string
	err := db.db.QueryRow(`
		SELECT t.chat_id FROM threads t
		JOIN user_messages root ON root.id = t.parent_message_id AND root.local_chat_id = t.chat_id
		WHERE t.thread_id = ? AND t.parent_message_id = t.thread_id
			AND NOT root.hide AND NOT root.deleted AND NOT root.deleted_for_me
			AND COALESCE(root.thread_id, '') = ''`, threadID).Scan(&chatID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", common.ErrRecordNotFound
	}
	return chatID, err
}

func (db sqlitePersistence) threadByID(queryer threadSummaryQuerier, chatID, threadID string) (*Thread, error) {
	var thread Thread
	row := queryer.QueryRowContext(context.Background(), threadMetadataSelect+`
        WHERE thread_id = ? AND chat_id = ?`, ChatTypeOneToOne, threadID, chatID)
	err := scanThreadMetadata(row, &thread)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, common.ErrRecordNotFound
	}
	if err != nil {
		return nil, err
	}
	db.applyThreadArchiveState(&thread)
	return &thread, nil
}

// ThreadWithSummaryByID returns one thread with the data required by a thread card.
func (db sqlitePersistence) ThreadWithSummaryByID(chatID string, threadID string) (*Thread, error) {
	threads, err := db.readThreadsWithSummaries(defaultThreadParticipantPreviewLimit,
		func(queryer threadSummaryQuerier) ([]*Thread, error) {
			thread, err := db.threadByID(queryer, chatID, threadID)
			if err != nil {
				return nil, err
			}
			return []*Thread{thread}, nil
		})
	if err != nil {
		return nil, err
	}
	return threads[0], nil
}

func (db sqlitePersistence) ThreadsByChatID(chatID string) ([]*Thread, error) {
	rows, err := db.db.Query(`
		SELECT
			t.thread_id,
			t.chat_id,
			t.parent_message_id,
			t.name,
			t.creator_id,
			t.muted,
			t.muted_till,
			t.deleted, t.deleted_clock, t.deleted_by, t.deleted_at,
			t.read_messages_at_clock_value,
			t.last_activity_at,
			t.followed, t.followed_clock,
			COUNT(CASE WHEN um.seen = 0 AND NOT(um.hide) AND NOT(um.deleted) AND NOT(um.deleted_for_me) THEN 1 END),
			COUNT(CASE WHEN um.seen = 0 AND NOT(um.hide) AND NOT(um.deleted) AND NOT(um.deleted_for_me) AND (um.mentioned OR um.replied OR (chats.type = ? AND NOT(t.muted))) THEN 1 END)
		FROM threads t
		LEFT JOIN user_messages parent
			ON parent.id = t.parent_message_id
		LEFT JOIN chats
			ON chats.id = t.chat_id
		LEFT JOIN user_messages um
			ON um.local_chat_id = t.chat_id
			AND um.thread_id = t.thread_id
		WHERE t.chat_id = ?
		GROUP BY t.thread_id, t.chat_id, t.parent_message_id, t.name, t.creator_id, t.read_messages_at_clock_value, t.last_activity_at, t.followed, t.followed_clock, chats.type
		ORDER BY COALESCE(parent.clock_value, 0) DESC, t.thread_id DESC`, ChatTypeOneToOne, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	threads := make([]*Thread, 0)
	for rows.Next() {
		thread := &Thread{}
		var muteTill sql.NullTime
		err = rows.Scan(&thread.ThreadID, &thread.ChatID, &thread.ParentMessageID, &thread.Name, &thread.CreatorID, &thread.Muted, &muteTill, &thread.Deleted, &thread.DeletedClock, &thread.DeletedBy, &thread.DeletedAt, &thread.ReadMessagesAtClockValue, &thread.LastActivityAt, &thread.Followed, &thread.FollowedClock, &thread.UnviewedMessagesCount, &thread.UnviewedMentionsCount)
		if muteTill.Valid {
			thread.MuteTill = muteTill.Time
		}
		if err != nil {
			return nil, err
		}

		threads = append(threads, thread)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	db.applyThreadArchiveState(threads...)

	return threads, nil
}

// ThreadsByChatIDs returns the threads of several chats at once, so a client opening a section
// does not have to issue one query per chat.
func (db sqlitePersistence) ThreadsByChatIDs(chatIDs []string) ([]*Thread, error) {
	threads := make([]*Thread, 0)
	if len(chatIDs) == 0 {
		return threads, nil
	}

	uniqueChatIDs := make([]string, 0, len(chatIDs))
	seenChatIDs := make(map[string]struct{}, len(chatIDs))
	for _, chatID := range chatIDs {
		if _, seen := seenChatIDs[chatID]; seen {
			continue
		}
		seenChatIDs[chatID] = struct{}{}
		uniqueChatIDs = append(uniqueChatIDs, chatID)
	}

	const maxSQLiteHostParameters = 999
	for start := 0; start < len(uniqueChatIDs); start += maxSQLiteHostParameters {
		end := start + maxSQLiteHostParameters
		if end > len(uniqueChatIDs) {
			end = len(uniqueChatIDs)
		}

		batch := uniqueChatIDs[start:end]
		args := make([]interface{}, 0, len(batch)+1)
		args = append(args, ChatTypeOneToOne)
		for _, chatID := range batch {
			args = append(args, chatID)
		}

		// nolint: gosec
		query := fmt.Sprintf(threadMetadataSelect+`
			WHERE threads.chat_id IN (%s)`, strings.Repeat(",?", len(batch))[1:])

		rows, err := db.db.Query(query, args...)
		if err != nil {
			return nil, err
		}

		for rows.Next() {
			thread := &Thread{}
			err = scanThreadMetadata(rows, thread)
			if err != nil {
				rows.Close()
				return nil, err
			}

			threads = append(threads, thread)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}

	sort.Slice(threads, func(i, j int) bool {
		if threads[i].ChatID != threads[j].ChatID {
			return threads[i].ChatID < threads[j].ChatID
		}
		if threads[i].Name != threads[j].Name {
			return threads[i].Name < threads[j].Name
		}
		return threads[i].ThreadID < threads[j].ThreadID
	})
	db.applyThreadArchiveState(threads...)

	return threads, nil
}

// ThreadsWithSummariesByParentMessageIDs returns enriched threads whose parent
// messages belong to the requested message page.
func (db sqlitePersistence) ThreadsWithSummariesByParentMessageIDs(chatID string, parentMessageIDs []string, participantPreviewLimit int) ([]*Thread, error) {
	if len(parentMessageIDs) == 0 {
		return []*Thread{}, nil
	}
	if participantPreviewLimit < 0 {
		participantPreviewLimit = 0
	}
	return db.readThreadsWithSummaries(participantPreviewLimit,
		func(queryer threadSummaryQuerier) ([]*Thread, error) {
			return db.threadsByParentMessageIDs(queryer, chatID, parentMessageIDs)
		})
}

func (db sqlitePersistence) threadsByParentMessageIDs(queryer threadSummaryQuerier, chatID string, parentMessageIDs []string) ([]*Thread, error) {
	threads := make([]*Thread, 0)
	args := make([]interface{}, 0, len(parentMessageIDs)+2)
	args = append(args, ChatTypeOneToOne, chatID)
	for _, parentMessageID := range parentMessageIDs {
		args = append(args, parentMessageID)
	}

	// nolint: gosec
	query := fmt.Sprintf(`
		SELECT
			threads.thread_id,
			threads.chat_id,
			threads.parent_message_id,
			threads.name,
			threads.creator_id,
			threads.muted,
			threads.muted_till,
			threads.last_activity_at,
			threads.deleted, threads.deleted_clock, threads.deleted_by, threads.deleted_at,
			threads.followed, threads.followed_clock,
			(SELECT COUNT(1) FROM user_messages WHERE local_chat_id = threads.chat_id AND thread_id = threads.thread_id AND seen = 0 AND NOT(hide) AND NOT(deleted) AND NOT(deleted_for_me)),
			(SELECT COUNT(1) FROM user_messages WHERE local_chat_id = threads.chat_id AND thread_id = threads.thread_id AND seen = 0 AND NOT(hide) AND NOT(deleted) AND NOT(deleted_for_me) AND (mentioned OR replied OR (chats.type = ? AND NOT(threads.muted))))
		FROM threads
		LEFT JOIN chats ON chats.id = threads.chat_id
		WHERE threads.chat_id = ? AND threads.parent_message_id IN (%s)`, strings.Repeat(",?", len(parentMessageIDs))[1:])

	rows, err := queryer.QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		thread := &Thread{}
		var muteTill sql.NullTime
		if err := rows.Scan(&thread.ThreadID, &thread.ChatID, &thread.ParentMessageID, &thread.Name, &thread.CreatorID, &thread.Muted, &muteTill, &thread.LastActivityAt, &thread.Deleted, &thread.DeletedClock, &thread.DeletedBy, &thread.DeletedAt, &thread.Followed, &thread.FollowedClock, &thread.UnviewedMessagesCount, &thread.UnviewedMentionsCount); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if muteTill.Valid {
			thread.MuteTill = muteTill.Time
		}
		threads = append(threads, thread)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	db.applyThreadArchiveState(threads...)
	return threads, nil
}
func (db sqlitePersistence) MessageByChatID(chatID string, threadID string, currCursor string, limit int, threadsEnabled bool) ([]*common.Message, string, error) {
	cursorWhere := ""
	if currCursor != "" {
		cursorWhere = "AND cursor <= ?" //nolint: goconst
	}
	args := []interface{}{chatID}

	var threadWhere string
	if threadID != "" {
		threadWhere = "AND m1.thread_id = ?"
		args = append(args, threadID)
	} else if threadsEnabled {
		// If threads are enabled, we want to only fetch messages that are not part of any thread (i.e., top-level messages).
		// If threads are disabled, then we are backwards compatible and messages in threads are treated as normal messages, so we don't filter them out.
		threadWhere = "AND (m1.thread_id IS NULL OR m1.thread_id = '')"
	}

	if currCursor != "" {
		args = append(args, currCursor)
	}
	// Build a new column `cursor` at the query time by having a fixed-sized clock value at the beginning
	// concatenated with message ID. Results are sorted using this new column.
	// This new column values can also be returned as a cursor for subsequent requests.
	where := fmt.Sprintf(`
            WHERE
                NOT(m1.hide) AND m1.local_chat_id = ? %s %s
            ORDER BY cursor DESC
            LIMIT ?`, threadWhere, cursorWhere)

	query := db.buildMessagesQueryWithAdditionalFields(cursorField, where)
	rows, err := db.db.Query(
		query,
		append(args, limit+1)..., // take one more to figure our whether a cursor should be returned
	)
	if err != nil {
		return nil, "", err
	}
	result, cursors, err := getMessagesAndCursorsFromScanRows(db, rows)
	if err == nil {
		err = rows.Err()
	}
	closeErr := rows.Close()
	if err != nil {
		return nil, "", err
	}
	if closeErr != nil {
		return nil, "", closeErr
	}

	var newCursor string
	if len(result) > limit {
		newCursor = cursors[limit]
		result = result[:limit]
	}
	if threadsEnabled && threadID == "" {
		// This optional hint must not discard messages on a metadata failure.
		_ = db.populateMessageThreadPresence(chatID, result)
	}
	return result, newCursor, nil
}

func (db sqlitePersistence) populateMessageThreadPresence(chatID string, messages []*common.Message) error {
	if len(messages) == 0 {
		return nil
	}
	args := make([]interface{}, 0, len(messages)+1)
	args = append(args, chatID)
	for _, message := range messages {
		args = append(args, message.ID)
	}
	query := sqlutil.In(`SELECT parent_message_id FROM threads
		WHERE chat_id = ? AND parent_message_id IN (%s)`, len(messages))
	rows, err := db.db.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	parents := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		parents[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, message := range messages {
		hasThread := parents[message.ID]
		message.HasThread = &hasThread
	}
	return nil
}

func (db sqlitePersistence) FirstUnseenMessageID(chatID string) (string, error) {
	var id string
	err := db.db.QueryRow(`
			SELECT
				id
			FROM
				user_messages m1
			WHERE
				m1.local_chat_id = ?
				AND NOT(m1.seen) AND NOT(m1.hide) AND NOT(m1.deleted) AND NOT(m1.deleted_for_me)
			ORDER BY m1.clock_value ASC
			LIMIT 1`,
		chatID).Scan(&id)

	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

// Get last chat message that is not hide or deleted or deleted_for_me
func (db sqlitePersistence) LatestMessageByChatID(chatID string) ([]*common.Message, error) {
	args := []interface{}{chatID}
	where := `WHERE
                NOT(m1.hide) AND NOT(m1.deleted) AND NOT(m1.deleted_for_me) AND m1.local_chat_id = ?
            ORDER BY cursor DESC
            LIMIT ?`

	query := db.buildMessagesQueryWithAdditionalFields(cursorField, where)

	rows, err := db.db.Query(
		query,
		append(args, 2)..., // take one more to figure our whether a cursor should be returned
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result, _, err := getMessagesAndCursorsFromScanRows(db, rows)
	if err != nil {
		return nil, err
	}

	if len(result) > 1 {
		result = result[:1]
	}
	return result, nil
}

func (db sqlitePersistence) latestIncomingMessageClock(chatID string) (uint64, error) {
	var clock uint64
	err := db.db.QueryRow(
		fmt.Sprintf(
			`
			SELECT
                clock_value
			FROM
				user_messages m1
			WHERE
				m1.local_chat_id = ? AND m1.outgoing_status = ''
			%s DESC
			LIMIT 1
		`, cursor),
		chatID).Scan(&clock)
	if err != nil {
		return 0, err
	}
	return clock, nil
}

func (db sqlitePersistence) latestThreadReadClock(chatID string, threadID string) (uint64, error) {
	// Marking a thread unread can also clear the seen flag on outgoing replies.
	var clock uint64
	err := db.db.QueryRow(`
		SELECT
			clock_value
		FROM
			user_messages
		WHERE
			local_chat_id = ? AND thread_id = ? AND (outgoing_status = '' OR seen = 0)
		ORDER BY clock_value DESC
		LIMIT 1`, chatID, threadID).Scan(&clock)
	if err != nil {
		return 0, err
	}
	return clock, nil
}

func (db sqlitePersistence) PendingContactRequests(currCursor string, limit int) ([]*common.Message, string, error) {
	cursorWhere := ""
	if currCursor != "" {
		cursorWhere = "AND cursor <= ?" //nolint: goconst
	}
	args := []interface{}{protobuf.ChatMessage_CONTACT_REQUEST}
	if currCursor != "" {
		args = append(args, currCursor)
	}
	// Build a new column `cursor` at the query time by having a fixed-sized clock value at the beginning
	// concatenated with message ID. Results are sorted using this new column.
	// This new column values can also be returned as a cursor for subsequent requests.
	where := fmt.Sprintf(`
            WHERE
                NOT(m1.hide) AND NOT(m1.seen) AND m1.content_type = ? %s
            ORDER BY cursor DESC
            LIMIT ?`, cursorWhere)

	query := db.buildMessagesQueryWithAdditionalFields(cursorField, where)
	rows, err := db.db.Query(
		query,
		append(args, limit+1)..., // take one more to figure our whether a cursor should be returned
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	result, cursors, err := getMessagesAndCursorsFromScanRows(db, rows)
	if err != nil {
		return nil, "", err
	}

	var newCursor string
	if len(result) > limit {
		newCursor = cursors[limit]
		result = result[:limit]
	}
	return result, newCursor, nil
}

func (db sqlitePersistence) LatestPendingContactRequestIDForContact(contactID string) (string, error) {
	var id string
	err := db.db.QueryRow(
		fmt.Sprintf(
			`
			SELECT
                                id
			FROM
				user_messages m1
			WHERE
				m1.local_chat_id = ? AND m1.content_type = ?
			ORDER BY %s DESC
			LIMIT 1
		`, cursor),
		contactID, protobuf.ChatMessage_CONTACT_REQUEST).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}

	if err != nil {
		return "", err
	}
	return id, nil
}

func (db sqlitePersistence) LatestContactRequests() ([]LatestContactRequest, error) {
	res := make([]LatestContactRequest, 0)
	rows, err := db.db.Query(
		fmt.Sprintf(
			`
			SELECT
                                id, contact_request_state, local_chat_id
			FROM
				user_messages m1
			WHERE
				m1.content_type = ?
			ORDER BY %s DESC
			LIMIT 200
		`, cursor), protobuf.ChatMessage_CONTACT_REQUEST)

	if err != nil {
		return res, err
	}

	defer rows.Close()

	for rows.Next() {
		var id string
		var contactRequestState sql.NullInt64
		var localChatID string
		err := rows.Scan(&id, &contactRequestState, &localChatID)

		if err != nil {
			return nil, err
		}
		res = append(res, LatestContactRequest{
			MessageID:           id,
			ContactRequestState: common.ContactRequestState(contactRequestState.Int64),
			ContactID:           localChatID,
		})
	}

	return res, nil
}

// AllMessageByChatIDWhichMatchPattern returns all messages which match the search
// term, for a given chatID in descending order.
// Ordering is accomplished using two concatenated values: ClockValue and ID.
// These two values are also used to compose a cursor which is returned to the result.
func (db sqlitePersistence) AllMessageByChatIDWhichMatchTerm(chatID string, searchTerm string, caseSensitive bool) ([]*common.Message, error) {
	return db.messagesByChatIDWhichMatchTerm(chatID, "", searchTerm, caseSensitive)
}

func (db sqlitePersistence) AllMessagesFromThreadWhichMatchTerm(chatID, threadID, searchTerm string, caseSensitive bool) ([]*common.Message, error) {
	if chatID == "" || threadID == "" {
		return nil, fmt.Errorf("chat and thread IDs are required")
	}
	return db.messagesByChatIDWhichMatchTerm(chatID, threadID, searchTerm, caseSensitive)
}

func (db sqlitePersistence) messagesByChatIDWhichMatchTerm(chatID, threadID, searchTerm string, caseSensitive bool) ([]*common.Message, error) {
	if searchTerm == "" {
		return nil, fmt.Errorf("empty search term")
	}

	searchCond := ""
	if caseSensitive {
		searchCond = "AND " + caseSensitiveSearchCond
	} else {
		searchCond = "AND " + caseInsensitiveSearchCond
	}

	locationCond := "m1.local_chat_id = ?"
	args := []interface{}{chatID}
	if threadID != "" {
		// Use the chat/thread index for replies and include the root shown in the thread.
		// An OR on the outer query would scan the entire parent chat.
		locationCond = `m1.id IN (
			SELECT id FROM user_messages WHERE local_chat_id = ? AND thread_id = ?
			UNION SELECT root.id FROM threads t
			JOIN user_messages root ON root.id = t.parent_message_id
			WHERE t.chat_id = ? AND t.thread_id = ? AND root.local_chat_id = t.chat_id
		)`
		args = []interface{}{chatID, threadID, chatID, threadID}
	}
	args = append(args, searchTerm, searchTerm, searchTerm)

	where := fmt.Sprintf(`
            WHERE
                NOT(m1.hide) AND %s %s
            ORDER BY cursor DESC`, locationCond, searchCond)
	query := db.buildMessagesQueryWithAdditionalFields(cursorField, where)
	rows, err := db.db.Query(query, args...)

	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return getMessagesFromScanRows(db, rows, true)
}

// AllMessagesFromChatsAndCommunitiesWhichMatchTerm returns all messages which match the search
// term, if they belong to either any chat from the chatIds array or any channel of any community
// from communityIds array.
// Ordering is accomplished using two concatenated values: ClockValue and ID.
// These two values are also used to compose a cursor which is returned to the result.
func (db sqlitePersistence) AllMessagesFromChatsAndCommunitiesWhichMatchTerm(communityIds []string, chatIds []string, searchTerm string, caseSensitive bool) ([]*common.Message, error) {
	if searchTerm == "" {
		return nil, fmt.Errorf("empty search term")
	}

	chatsCond := ""
	if len(chatIds) > 0 {
		inVector := strings.Repeat("?, ", len(chatIds)-1) + "?"
		chatsCond = `m1.local_chat_id IN (%s)`
		chatsCond = fmt.Sprintf(chatsCond, inVector)
	}

	communitiesCond := ""
	if len(communityIds) > 0 {
		inVector := strings.Repeat("?, ", len(communityIds)-1) + "?"
		communitiesCond = `m1.local_chat_id IN (SELECT id FROM chats WHERE community_id IN (%s))`
		communitiesCond = fmt.Sprintf(communitiesCond, inVector)
	}

	searchCond := ""
	if caseSensitive {
		searchCond = caseSensitiveSearchCond
	} else {
		searchCond = caseInsensitiveSearchCond
	}

	finalCond := "AND %s AND %s"
	if len(communityIds) > 0 && len(chatIds) > 0 {
		finalCond = "AND (%s OR %s) AND %s"
		finalCond = fmt.Sprintf(finalCond, chatsCond, communitiesCond, searchCond)
	} else if len(chatIds) > 0 {
		finalCond = fmt.Sprintf(finalCond, chatsCond, searchCond)
	} else if len(communityIds) > 0 {
		finalCond = fmt.Sprintf(finalCond, communitiesCond, searchCond)
	} else {
		return nil, fmt.Errorf("you must specify either community ids or chat ids or both")
	}

	var parameters []string
	parameters = append(parameters, chatIds...)
	parameters = append(parameters, communityIds...)
	parameters = append(parameters, searchTerm)
	parameters = append(parameters, searchTerm)
	parameters = append(parameters, searchTerm)

	idsArgs := make([]interface{}, 0, len(parameters))
	for _, param := range parameters {
		idsArgs = append(idsArgs, param)
	}

	where := fmt.Sprintf(`
            WHERE
                NOT(m1.hide) %s
            ORDER BY cursor DESC`, finalCond)

	finalQuery := db.buildMessagesQueryWithAdditionalFields(cursorField, where)
	rows, err := db.db.Query(finalQuery, idsArgs...)

	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return getMessagesFromScanRows(db, rows, true)
}

func (db sqlitePersistence) AllChatIDsByCommunity(tx *sql.Tx, communityID string) ([]string, error) {
	var err error
	var rows *sql.Rows
	query := "SELECT id FROM chats WHERE community_id = ?"
	if tx == nil {
		rows, err = db.db.Query(query, communityID)
	} else {
		rows, err = tx.Query(query, communityID)
	}

	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var rst []string

	for rows.Next() {
		var chatID string
		err = rows.Scan(&chatID)
		if err != nil {
			return nil, err
		}
		rst = append(rst, chatID)
	}

	return rst, nil
}

func (db sqlitePersistence) CountActiveChattersInCommunity(communityID string, activeAfterTimestamp int64) (uint, error) {
	var activeChattersCount uint
	err := db.db.QueryRow(
		`
			SELECT COUNT(DISTINCT source)
			FROM user_messages
			JOIN chats ON user_messages.local_chat_id = chats.id
			WHERE chats.community_id = ?
			AND user_messages.timestamp >= ?
		`, communityID, activeAfterTimestamp).Scan(&activeChattersCount)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	return activeChattersCount, nil
}

// PinnedMessageByChatID returns all pinned messages for a given chatID in descending order.
// Ordering is accomplished using two concatenated values: ClockValue and ID.
// These two values are also used to compose a cursor which is returned to the result.
func (db sqlitePersistence) PinnedMessageByChatIDs(chatIDs []string, currCursor string, limit int) ([]*common.PinnedMessage, string, error) {
	cursorWhere := ""
	if currCursor != "" {
		cursorWhere = "AND cursor <= ?" //nolint: goconst
	}
	args := make([]interface{}, len(chatIDs))
	for i, v := range chatIDs {
		args[i] = v
	}
	if currCursor != "" {
		args = append(args, currCursor)
	}

	limitStr := ""
	if limit > -1 {
		args = append(args, limit+1) // take one more to figure our whether a cursor should be returned
	}
	// Build a new column `cursor` at the query time by having a fixed-sized clock value at the beginning
	// concatenated with message ID. Results are sorted using this new column.
	// This new column values can also be returned as a cursor for subsequent requests.
	allFields := db.tableUserMessagesAllFieldsJoin()
	rows, err := db.db.Query(
		fmt.Sprintf(`
 			SELECT
 				%s,
 				pm.clock_value as pinnedAt,
                                %s
 			FROM
 				pin_messages pm
 			JOIN
 				user_messages m1
 			ON
 				pm.message_id = m1.id
 			LEFT JOIN
 				user_messages m2
 			ON
				m1.response_to = m2.id AND m1.local_chat_id = m2.local_chat_id
 			LEFT JOIN
 				contacts c
 			ON
 				m1.source = c.id

       LEFT JOIN
             discord_messages dm
       ON
       m1.discord_message_id = dm.id

       LEFT JOIN
             discord_message_authors dm_author
       ON
       dm.author_id = dm_author.id

       LEFT JOIN
              discord_message_attachments dm_attachment
			 ON
       dm.id = dm_attachment.discord_message_id

			 LEFT JOIN
							discord_messages m2_dm
			 ON
			 m2.discord_message_id = m2_dm.id

				LEFT JOIN
							discord_message_authors m2_dm_author
			 ON
			 m2_dm.author_id = m2_dm_author.id

			 LEFT JOIN bridge_messages bm
			 ON m1.id = bm.user_messages_id

			LEFT JOIN bridge_messages bm_response
			ON m2.id = bm_response.user_messages_id

 			WHERE
 				pm.pinned = 1
 				AND NOT(m1.hide) AND m1.local_chat_id IN %s %s
				AND m1.deleted = 0
 			ORDER BY cursor DESC
 			%s
 		`, allFields, cursorField, "(?"+strings.Repeat(",?", len(chatIDs)-1)+")", cursorWhere, limitStr),
		args..., // take one more to figure our whether a cursor should be returned
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	result, cursors, err := getPinnedMessagesAndCursorsFromScanRows(db, rows)
	if err != nil {
		return nil, "", err
	}

	var newCursor string

	if limit > -1 && len(result) > limit && cursors != nil {
		newCursor = cursors[limit]
		result = result[:limit]
	}
	return result, newCursor, nil
}

func (db sqlitePersistence) PinnedMessageByChatID(chatID string, currCursor string, limit int) ([]*common.PinnedMessage, string, error) {
	return db.PinnedMessageByChatIDs([]string{chatID}, currCursor, limit)
}

// MessageByChatIDs returns all messages for a given chatIDs in descending order.
// Ordering is accomplished using two concatenated values: ClockValue and ID.
// These two values are also used to compose a cursor which is returned to the result.
func (db sqlitePersistence) MessageByChatIDs(chatIDs []string, currCursor string, limit int) ([]*common.Message, string, error) {
	cursorWhere := ""
	if currCursor != "" {
		cursorWhere = "AND cursor <= ?" //nolint: goconst
	}
	args := make([]interface{}, len(chatIDs))
	for i, v := range chatIDs {
		args[i] = v
	}
	if currCursor != "" {
		args = append(args, currCursor)
	}
	// Build a new column `cursor` at the query time by having a fixed-sized clock value at the beginning
	// concatenated with message ID. Results are sorted using this new column.
	// This new column values can also be returned as a cursor for subsequent requests.
	where := fmt.Sprintf(`
			WHERE
				NOT(m1.hide) AND m1.local_chat_id IN %s %s
			ORDER BY cursor DESC
			LIMIT ?
		`, "(?"+strings.Repeat(",?", len(chatIDs)-1)+")", cursorWhere)
	query := db.buildMessagesQueryWithAdditionalFields(cursorField, where)
	rows, err := db.db.Query(
		query,
		append(args, limit+1)..., // take one more to figure our whether a cursor should be returned
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	result, cursors, err := getMessagesAndCursorsFromScanRows(db, rows)
	if err != nil {
		return nil, "", err
	}

	var newCursor string
	if len(result) > limit {
		newCursor = cursors[limit]
		result = result[:limit]
	}
	return result, newCursor, nil
}

// AllMessagesForBackup fetches all messages and pins
// with their non-retracted emoji reactions in a single query, and assembles them into
// protobuf-backed structures suitable for backups.
func (db sqlitePersistence) AllMessagesForBackup() ([]*protobuf.BackedUpMessage, error) {
	query := `SELECT ` + userMessagesProtobufFields + `
			FROM user_messages m1
            LEFT JOIN pin_messages pm
                ON pm.message_id = m1.id AND pm.pinned = 1
			LEFT JOIN emoji_reactions e
			  ON e.message_id = m1.id AND NOT(e.retracted)
			WHERE NOT(m1.hide) AND (discord_message_id IS NULL OR discord_message_id == '')
			ORDER BY m1.local_chat_id, m1.id, e.clock_value`

	rows, err := db.db.Query(query)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return []*protobuf.BackedUpMessage{}, nil
		}
		return nil, err
	}
	defer rows.Close()

	messages := make(map[string]*protobuf.BackedUpMessage)
	order := make([]string, 0, 128)

	for rows.Next() {
		var (
			// message fields
			msgID, msgSource, msgText, msgLocalChatID string
			msgTimestamp, msgClockValue               uint64
			msgContentType                            int64
			msgType                                   int64
			msgResponseTo                             string
			msgThreadID                               string
			msgStartsThread                           bool
			pinnedBy                                  sql.NullString
			// reaction fields (nullable)
			rClock                        sql.NullInt64
			rSource                       sql.NullString
			rEmoji                        sql.NullString
			serializedLinks               []byte
			serializedUnfurledLinks       []byte
			serializedPaymentRequests     []byte
			serializedUnfurledStatusLinks []byte
		)

		sticker := &protobuf.StickerMessage{}
		image := &protobuf.ImageMessage{}

		// keep the same order as in tableUserMessagesProtobufFields
		if err := rows.Scan(
			&msgID,
			&msgTimestamp,
			&msgClockValue,
			&msgText,
			&msgSource,
			&msgResponseTo,
			&msgThreadID,
			&msgStartsThread,
			&msgLocalChatID,
			&msgType,
			&msgContentType,

			&sticker.Pack,
			&sticker.Hash,

			&image.Payload,
			&image.Format,
			&image.AlbumId,
			&image.AlbumImagesCount,
			&image.Width,
			&image.Height,

			&serializedLinks,
			&serializedUnfurledLinks,
			&serializedUnfurledStatusLinks,

			&serializedPaymentRequests,

			&pinnedBy,

			&rClock,
			&rSource,
			&rEmoji,
		); err != nil {
			return nil, err
		}

		bm, ok := messages[msgID]
		if !ok {
			bm = &protobuf.BackedUpMessage{
				Id:           msgID,
				Timestamp:    msgTimestamp,
				Clock:        msgClockValue,
				Text:         msgText,
				From:         msgSource,
				ResponseTo:   msgResponseTo,
				ThreadId:     msgThreadID,
				StartsThread: msgStartsThread,
				ChatId:       msgLocalChatID,
				MessageType:  protobuf.MessageType(msgType),
				ContentType:  msgContentType,
			}
			if serializedUnfurledLinks != nil {
				err = json.Unmarshal(serializedUnfurledLinks, &bm.UnfurledLinks)
				if err != nil {
					return nil, err
				}
			}
			if serializedUnfurledStatusLinks != nil {
				// use proto.Marshal, because json.Marshal doesn't support `oneof` fields
				var links protobuf.UnfurledStatusLinks
				err = proto.Unmarshal(serializedUnfurledStatusLinks, &links)
				if err != nil {
					return nil, err
				}
				bm.UnfurledStatusLinks = &links
			}
			if serializedPaymentRequests != nil {
				err := json.Unmarshal(serializedPaymentRequests, &bm.PaymentRequests)
				if err != nil {
					return nil, err
				}
			}
			if pinnedBy.Valid {
				bm.PinnedBy = pinnedBy.String
			}

			switch bm.ContentType {
			case int64(protobuf.ChatMessage_STICKER):
				bm.Payload = &protobuf.BackedUpMessage_Sticker{Sticker: sticker}

			case int64(protobuf.ChatMessage_IMAGE):
				bm.Payload = &protobuf.BackedUpMessage_Image{Image: image}

			}
			messages[msgID] = bm
			order = append(order, msgID)
		}

		// Append reaction if present (LEFT JOIN may yield NULLs when none)
		if rEmoji.Valid {
			bm.EmojiReactions = append(bm.EmojiReactions, &protobuf.BackedUpEmojiReaction{
				Clock: uint64(rClock.Int64),
				From:  rSource.String,
				Emoji: rEmoji.String,
			})
		}
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Preserve row order grouping
	result := make([]*protobuf.BackedUpMessage, 0, len(order))
	for _, k := range order {
		result = append(result, messages[k])
	}
	return result, nil
}

func (db sqlitePersistence) SaveBackedUpMessages(messages []*protobuf.BackedUpMessage) error {
	return db.saveBackedUpMessages(messages, false)
}

// SaveMissingBackedUpMessages merges backup messages without replacing local copies
// or restoring messages covered by the receiving chat's history cutoff.
func (db sqlitePersistence) SaveMissingBackedUpMessages(messages []*protobuf.BackedUpMessage) error {
	return db.saveBackedUpMessages(messages, true)
}

func (db sqlitePersistence) saveBackedUpMessages(messages []*protobuf.BackedUpMessage, onlyMissing bool) error {
	if len(messages) == 0 {
		return nil
	}

	tx, err := db.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	query := sqlutil.In("INSERT OR REPLACE INTO user_messages("+userMessagesAllFields+") VALUES (%s)", db.tableUserMessagesAllFieldsCount())
	if onlyMissing {
		query = sqlutil.In("INSERT INTO user_messages("+userMessagesAllFields+") SELECT %s", db.tableUserMessagesAllFieldsCount()) + `
			WHERE NOT EXISTS (
				SELECT 1 FROM chats
				WHERE id = ? AND deleted_at_clock_value > 0 AND deleted_at_clock_value >= ?
			)
			ON CONFLICT(id) DO NOTHING`
	}
	stmt, err := tx.Prepare(query)
	if err != nil {
		return err
	}
	defer stmt.Close()

	inserted := make([]*protobuf.BackedUpMessage, 0, len(messages))
	for _, msg := range messages {
		values, err := db.backedUpMessageToUserMessageValues(msg)
		if err != nil {
			return err
		}
		if onlyMissing {
			values = append(values, msg.GetChatId(), msg.GetClock())
		}

		result, err := stmt.Exec(values...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count > 0 {
			inserted = append(inserted, msg)
		}
	}

	if err := db.saveBackedUpPinMessages(tx, inserted); err != nil {
		return err
	}
	if err := db.saveBackedUpEmojiReactions(tx, inserted); err != nil {
		return err
	}
	return tx.Commit()
}

func (db sqlitePersistence) saveBackedUpPinMessages(tx *sql.Tx, messages []*protobuf.BackedUpMessage) error {
	pinMessages := make([]*common.PinMessage, 0)

	for _, msg := range messages {
		if msg.PinnedBy == "" {
			continue
		}

		pinMessage := protobuf.PinMessage{
			Clock:       msg.Timestamp,
			MessageId:   msg.Id,
			ChatId:      msg.ChatId,
			MessageType: msg.MessageType,
			Pinned:      true,
		}
		pinMessages = append(pinMessages, &common.PinMessage{
			ID:               msg.Id, // TODO do we need a special ID?
			From:             msg.PinnedBy,
			PinMessage:       &pinMessage,
			WhisperTimestamp: msg.Timestamp,
		})
	}

	if len(pinMessages) == 0 {
		return nil
	}

	return db.savePinMessages(tx, pinMessages)
}

// saveBackedUpEmojiReactions persists emoji reactions found on backed up messages.
// Only non-retracted reactions are included in backups, so we store them directly.
func (db sqlitePersistence) saveBackedUpEmojiReactions(tx *sql.Tx, messages []*protobuf.BackedUpMessage) error {
	reactions := make([]*EmojiReaction, 0)
	for _, msg := range messages {
		if len(msg.EmojiReactions) == 0 {
			continue
		}
		for _, er := range msg.EmojiReactions {
			reactions = append(reactions, &EmojiReaction{
				EmojiReaction: &protobuf.EmojiReaction{
					Clock:       er.Clock,
					ChatId:      msg.ChatId,
					MessageId:   msg.Id,
					MessageType: msg.MessageType,
					Retracted:   false,
					Emoji:       er.Emoji,
				},
				From:        er.From,
				LocalChatID: msg.ChatId,
			})
		}
	}
	if len(reactions) == 0 {
		return nil
	}
	return saveEmojiReactions(tx, reactions)
}

// SaveEmojiReactions persists multiple emoji reactions efficiently in a single transaction.
func (db sqlitePersistence) SaveEmojiReactions(reactions []*EmojiReaction) error {
	tx, err := db.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := saveEmojiReactions(tx, reactions); err != nil {
		return err
	}
	return tx.Commit()
}

func saveEmojiReactions(tx *sql.Tx, reactions []*EmojiReaction) (err error) {
	query := "INSERT INTO emoji_reactions(id,clock_value,source,emoji_id,message_id,chat_id,local_chat_id,retracted,emoji) VALUES (?,?,?,?,?,?,?,?,?)"
	stmt, err := tx.Prepare(query)
	if err != nil {
		return
	}
	defer stmt.Close()

	for _, emojiReaction := range reactions {
		if emojiReaction == nil {
			continue
		}
		_, err = stmt.Exec(
			emojiReaction.ID(),
			emojiReaction.Clock,
			emojiReaction.From,
			emojiReaction.Type,
			emojiReaction.MessageId,
			emojiReaction.ChatId,
			emojiReaction.LocalChatID,
			emojiReaction.Retracted,
			emojiReaction.Emoji,
		)
		if err != nil {
			return
		}
	}
	return
}

func (db sqlitePersistence) backedUpMessageToUserMessageValues(message *protobuf.BackedUpMessage) ([]interface{}, error) {
	parsedText := markdown.Parse([]byte(message.Text), nil)
	jsonParsedText, err := json.Marshal(parsedText)
	if err != nil {
		return nil, err
	}

	rtl := common.IsRTL(message.Text)
	lineCount := strings.Count(message.Text, "\n")
	mentions, links := common.MentionsAndLinks(parsedText)
	var serializedMentions []byte
	if len(mentions) != 0 {
		serializedMentions, err = json.Marshal(mentions)
		if err != nil {
			return nil, err
		}
	}

	var serializedLinks []byte
	if len(links) != 0 {
		serializedLinks, err = json.Marshal(links)
		if err != nil {
			return nil, err
		}
	}

	sticker := message.GetSticker()
	if sticker == nil {
		sticker = &protobuf.StickerMessage{}
	}

	image := message.GetImage()
	if image == nil {
		image = &protobuf.ImageMessage{}
	}

	var serializedUnfurledLinks []byte
	if links := message.GetUnfurledLinks(); len(links) > 0 {
		serializedUnfurledLinks, err = json.Marshal(links)
		if err != nil {
			return nil, err
		}
	}

	var serializedUnfurledStatusLinks []byte
	if links := message.GetUnfurledStatusLinks(); links != nil {
		// use proto.Marshal, because json.Marshal doesn't support `oneof` fields
		serializedUnfurledStatusLinks, err = proto.Marshal(links)
		if err != nil {
			return nil, err
		}
	}

	var serializedPaymentRequests []byte
	if paymentRequests := message.GetPaymentRequests(); len(paymentRequests) > 0 {
		serializedPaymentRequests, err = json.Marshal(paymentRequests)
		if err != nil {
			return nil, err
		}
	}

	// Convert protobuf MessageType to the expected format
	messageType := message.MessageType

	return []interface{}{
		message.GetId(),               // id
		message.GetTimestamp(),        // whisper_timestamp
		message.GetFrom(),             // source
		message.GetText(),             // text
		message.GetContentType(),      // content_type
		"",                            // username (alias) - not available in BackedUpMessage
		message.GetTimestamp(),        // timestamp
		message.GetChatId(),           // chat_id
		message.GetChatId(),           // local_chat_id (same as chat_id) // TODO this should be adapated if 1-1
		messageType,                   // message_type
		message.GetClock(),            // clock_value
		true,                          // seen
		"",                            // outgoing_status
		jsonParsedText,                // parsed_text
		sticker.GetPack(),             // sticker_pack
		sticker.GetHash(),             // sticker_hash
		image.GetPayload(),            // image_payload
		int64(image.GetFormat()),      // image_type
		image.GetAlbumId(),            // album_id
		nil,                           // album_images
		image.GetAlbumImagesCount(),   // album_images_count
		image.GetWidth(),              // image_width
		image.GetHeight(),             // image_height
		"",                            // image_base64
		nil,                           // audio_payload
		0,                             // audio_type
		0,                             // audio_duration_ms
		"",                            // audio_base64
		"",                            // community_id
		serializedMentions,            // mentions
		serializedLinks,               // links
		serializedUnfurledLinks,       // unfurled_links
		serializedUnfurledStatusLinks, // unfurled_status_links
		"",                            // replace
		int64(0),                      // edited_at
		false,                         // deleted
		"",                            // deleted_by
		false,                         // deleted_for_me
		rtl,                           // rtl
		lineCount,                     // line_count
		message.GetResponseTo(),       // response_to
		uint32(0),                     // gap_from
		uint32(0),                     // gap_to
		0,                             // contact_request_state
		0,                             // contact_verification_state
		false,                         // mentioned
		false,                         // replied
		"",                            // discord_message_id
		serializedPaymentRequests,     // payment_requests
		message.GetThreadId(),         // thread_id
		message.GetStartsThread(),     // starts_thread
	}, nil
}

func (db sqlitePersistence) OldestMessageWhisperTimestampByChatIDs(chatIDs []string) (map[string]uint64, error) {
	if len(chatIDs) == 0 {
		return nil, nil
	}

	args := make([]any, len(chatIDs))
	for i, id := range chatIDs {
		args[i] = id
	}

	query := sqlutil.In(`
    SELECT
        m1.local_chat_id,
        m1.whisper_timestamp,
        MIN(substr('0000000000000000000000000000000000000000000000000000000000000000' || m1.clock_value, -64, 64) || m1.id)
    FROM user_messages m1
    WHERE m1.local_chat_id IN (%s)
    GROUP BY m1.local_chat_id
`, len(chatIDs))

	rows, err := db.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]uint64)
	for rows.Next() {
		var chatID string
		var whisperTimestamp uint64
		var cursor string
		if err := rows.Scan(&chatID, &whisperTimestamp, &cursor); err != nil {
			return nil, err
		}
		result[chatID] = whisperTimestamp
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return result, nil
}

// EmojiReactionsByChatID returns the emoji reactions for the queried messages, up to a maximum of 100, as it's a potentially unbound number.
// NOTE: This is not completely accurate, as the messages in the database might have change since the last call to `MessageByChatID`.
func (db sqlitePersistence) EmojiReactionsByChatID(chatID string, threadID string, currCursor string, limit int, threadsEnabled bool) ([]*EmojiReaction, error) {
	// Mirrors MessageByChatID: the reaction window has to be drawn from the same set of messages
	// the caller is paging through, otherwise thread replies crowd the base chat out of the
	// subquery's LIMIT and their reactions silently stop loading (and vice versa).
	// When threads are enabled and no thread is requested, only top-level messages are considered.
	topLevelOnly := 0
	if threadID == "" && threadsEnabled {
		topLevelOnly = 1
	}
	args := []interface{}{chatID, chatID, threadID, threadID, topLevelOnly, currCursor, currCursor, limit}
	// NOTE: We match against local_chat_id for security reasons.
	// As a user could potentially send an emoji reaction for a one to
	// one/group chat that has no access to.
	// We also limit the number of emoji to a reasonable number (1000)
	// for now, as we don't want the client to choke on this.
	// The issue is that your own emoji might not be returned in such cases,
	// allowing the user to react to a post multiple times.
	// Jakubgs: Returning the whole list seems like a real overkill.
	// This will get very heavy in threads that have loads of reactions on loads of messages.
	// A more sensible response would just include a count and a bool telling you if you are in the list.
	query := `
			SELECT
			    e.clock_value,
			    e.source,
			    e.emoji_id,
			    e.message_id,
			    e.chat_id,
			    e.local_chat_id,
			    e.retracted,
				e.emoji
			FROM
				emoji_reactions e
			WHERE NOT(e.retracted)
			AND
			e.local_chat_id = ?
			AND
			e.message_id IN
			(SELECT id FROM user_messages m1 WHERE NOT(m1.hide) AND m1.local_chat_id = ?
			AND (? = '' OR m1.thread_id = ?)
			AND (? = 0 OR m1.thread_id IS NULL OR m1.thread_id = '')
			AND (? = '' OR ` + cursor + ` <= ?)
			ORDER BY ` + cursor + ` DESC LIMIT ?)
			LIMIT 1000
		`

	rows, err := db.db.Query(
		query,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanEmojiReactions(rows)
}

// emojiReactionsByChatIDsMessageIDs reuses the message page selected by the caller.
func (db sqlitePersistence) emojiReactionsByChatIDsMessageIDs(chatIDs, messageIDs []string) ([]*EmojiReaction, error) {
	if len(chatIDs) == 0 || len(messageIDs) == 0 {
		return nil, nil
	}
	args := make([]interface{}, 0, len(chatIDs)+len(messageIDs))
	for _, id := range chatIDs {
		args = append(args, id)
	}
	for _, id := range messageIDs {
		args = append(args, id)
	}
	// Keep chat authorization and visibility checks even when IDs are supplied.
	// nolint: gosec
	query := fmt.Sprintf(`
		SELECT e.clock_value, e.source, e.emoji_id, e.message_id,
			e.chat_id, e.local_chat_id, e.retracted, e.emoji
		FROM emoji_reactions e
		WHERE NOT(e.retracted)
			AND e.local_chat_id IN (%s)
			AND e.message_id IN (%s)
			AND EXISTS (SELECT 1 FROM user_messages m
				WHERE m.id = e.message_id AND m.local_chat_id = e.local_chat_id AND NOT(m.hide))
		LIMIT 1000`, strings.Repeat(",?", len(chatIDs))[1:], strings.Repeat(",?", len(messageIDs))[1:])
	rows, err := db.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEmojiReactions(rows)
}

func scanEmojiReactions(rows *sql.Rows) ([]*EmojiReaction, error) {
	var result []*EmojiReaction
	for rows.Next() {
		emojiReaction := NewEmojiReaction()
		err := rows.Scan(&emojiReaction.Clock,
			&emojiReaction.From,
			&emojiReaction.Type,
			&emojiReaction.MessageId,
			&emojiReaction.ChatId,
			&emojiReaction.LocalChatID,
			&emojiReaction.Retracted,
			&emojiReaction.Emoji,
		)
		if err != nil {
			return nil, err
		}

		result = append(result, emojiReaction)
	}

	return result, rows.Err()
}

// EmojiReactionsByChatIDMessageID returns the emoji reactions for the queried message.
func (db sqlitePersistence) EmojiReactionsByChatIDMessageID(chatID string, messageID string) ([]*EmojiReaction, error) {

	args := []interface{}{chatID, messageID}
	query := `SELECT
			    e.clock_value,
			    e.source,
			    e.emoji_id,
			    e.message_id,
			    e.chat_id,
			    e.local_chat_id,
			    e.retracted,
				e.emoji
			FROM
				emoji_reactions e
			WHERE NOT(e.retracted)
			AND
			e.local_chat_id = ?
			AND
			e.message_id = ?
			LIMIT 1000`

	rows, err := db.db.Query(
		query,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*EmojiReaction
	for rows.Next() {
		emojiReaction := NewEmojiReaction()
		err := rows.Scan(&emojiReaction.Clock,
			&emojiReaction.From,
			&emojiReaction.Type,
			&emojiReaction.MessageId,
			&emojiReaction.ChatId,
			&emojiReaction.LocalChatID,
			&emojiReaction.Retracted,
			&emojiReaction.Emoji,
		)
		if err != nil {
			return nil, err
		}

		result = append(result, emojiReaction)
	}

	return result, nil
}

// EmojiReactionCountByChatIDMessageID returns the count of different emoji types on a message.
func (db sqlitePersistence) EmojiReactionCountByChatIDMessageID(chatID string, messageID string) (int, error) {
	args := []interface{}{chatID, messageID}
	query := `SELECT
			    COUNT(DISTINCT e.emoji)
			FROM
				emoji_reactions e
			WHERE NOT(e.retracted)
			AND
			e.local_chat_id = ?
			AND
			e.message_id = ?`

	var count int
	err := db.db.QueryRow(query, args...).Scan(&count)
	if err != nil {
		return 0, err
	}

	return count, nil
}

// EmojiReactionExistsOnMessage checks if a particular emoji type has already been added to a specific message.
func (db sqlitePersistence) EmojiReactionExistsOnMessage(chatID string, messageID string, emoji string) (bool, error) {
	args := []interface{}{chatID, messageID, emoji}
	query := `SELECT
			    COUNT(*)
			FROM
				emoji_reactions e
			WHERE NOT(e.retracted)
			AND
			e.local_chat_id = ?
			AND
			e.message_id = ?
			AND
			e.emoji = ?`

	var count int
	err := db.db.QueryRow(query, args...).Scan(&count)
	if err != nil {
		return false, err
	}

	return count > 0, nil
}

// EmojiReactionsByChatIDs returns the emoji reactions for the queried messages, up to a maximum of 100, as it's a potentially unbound number.
// NOTE: This is not completely accurate, as the messages in the database might have change since the last call to `MessageByChatID`.
func (db sqlitePersistence) EmojiReactionsByChatIDs(chatIDs []string, currCursor string, limit int) ([]*EmojiReaction, error) {
	chatsLen := len(chatIDs)
	args := make([]interface{}, 0, chatsLen*2+3)
	for _, v := range chatIDs {
		args = append(args, v)
	}
	for _, v := range chatIDs {
		args = append(args, v)
	}
	args = append(args, currCursor, currCursor, limit)
	// NOTE: We match against local_chat_id for security reasons.
	// As a user could potentially send an emoji reaction for a one to
	// one/group chat that has no access to.
	// We also limit the number of emoji to a reasonable number (1000)
	// for now, as we don't want the client to choke on this.
	// The issue is that your own emoji might not be returned in such cases,
	// allowing the user to react to a post multiple times.
	// Jakubgs: Returning the whole list seems like a real overkill.
	// This will get very heavy in threads that have loads of reactions on loads of messages.
	// A more sensible response would just include a count and a bool telling you if you are in the list.
	query := sqlutil.In(`
			SELECT
			    e.clock_value,
			    e.source,
			    e.emoji_id,
			    e.message_id,
			    e.chat_id,
			    e.local_chat_id,
			    e.retracted,
				e.emoji
			FROM
				emoji_reactions e
			WHERE NOT(e.retracted)
			AND
			e.local_chat_id IN (%s)
			AND
			e.message_id IN
			(SELECT id FROM user_messages m1 WHERE NOT(m1.hide) AND m1.local_chat_id IN (%s) AND (? = '' OR `+cursor+` <= ?)
			ORDER BY `+cursor+` DESC LIMIT ?)
			LIMIT 1000
		`, chatsLen, chatsLen)

	rows, err := db.db.Query(
		query,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*EmojiReaction
	for rows.Next() {
		emojiReaction := NewEmojiReaction()
		err := rows.Scan(&emojiReaction.Clock,
			&emojiReaction.From,
			&emojiReaction.Type,
			&emojiReaction.MessageId,
			&emojiReaction.ChatId,
			&emojiReaction.LocalChatID,
			&emojiReaction.Retracted,
			&emojiReaction.Emoji,
		)
		if err != nil {
			return nil, err
		}

		result = append(result, emojiReaction)
	}

	return result, nil
}
func (db sqlitePersistence) SaveMessages(messages []*common.Message) error {
	return db.saveMessages(messages, false)
}

func (db sqlitePersistence) SaveMessagesWithThreadNameUpdates(messages []*common.Message) error {
	return db.saveMessages(messages, true)
}

func (db sqlitePersistence) saveMessages(messages []*common.Message, updateThreadNames bool) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	return db.saveMessagesInTx(tx, messages, updateThreadNames)
}

func (db sqlitePersistence) saveMessagesInTx(tx *sql.Tx, messages []*common.Message, updateThreadNames bool) (err error) {
	query := sqlutil.In("INSERT INTO user_messages("+userMessagesAllFields+") VALUES (%s)", db.tableUserMessagesAllFieldsCount())
	stmt, err := tx.Prepare(query)
	if err != nil {
		return
	}

	defer stmt.Close()

	for _, msg := range messages {
		if msg.GetThreadId() != "" {
			var deleted bool
			var deletedBy string
			err = tx.QueryRow(`SELECT deleted, deleted_by FROM threads WHERE chat_id = ? AND thread_id = ?`, msg.LocalChatID, msg.GetThreadId()).Scan(&deleted, &deletedBy)
			if errors.Is(err, sql.ErrNoRows) {
				// Creation metadata may arrive after this reply. A deleted root
				// still suppresses the reply without granting creation rights.
				err = tx.QueryRow(`SELECT deleted, COALESCE(NULLIF(deleted_by, ''), source)
                    FROM user_messages WHERE local_chat_id = ? AND id = ? AND deleted`, msg.LocalChatID, msg.GetThreadId()).Scan(&deleted, &deletedBy)
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return
			}
			err = nil
			if deleted {
				msg.Deleted = true
				msg.DeletedBy = deletedBy
				msg.Seen = true
			}
		}
		var allValues []interface{}
		allValues, err = db.tableUserMessagesAllValues(msg)
		if err != nil {
			return
		}

		_, err = stmt.Exec(allValues...)
		if err != nil {
			return
		}
		if msg.Deleted && msg.GetThreadId() == "" {
			err = db.cascadeThreadFromDeletedParent(tx, msg.LocalChatID, msg.ID)
			if err != nil {
				return
			}
		}

		if updateThreadNames {
			err = db.updateThreadNameFromParentIfNeeded(tx, msg.ID, msg.LocalChatID, msg.Text)
			if err != nil {
				return
			}
		}

		if msg.ThreadMetadataCreationAuthorized && msg.GetThreadId() != "" {
			threadName := db.threadNameFromParent(tx, msg.GetThreadId())
			err = db.upsertPendingCreatorThread(tx, msg.GetThreadId(), msg.LocalChatID, msg.GetThreadId(), threadName, messageActivityTime(msg))
			if err != nil {
				return
			}
		}

		if msg.ContentType == protobuf.ChatMessage_BRIDGE_MESSAGE {
			// Edits re-save the same user_messages.id (PRIMARY KEY ON CONFLICT
			// REPLACE). The Discord/bridge message_id is not unique — two
			// distinct Status messages may carry the same foreign id.
			var hasMessage bool
			hasMessage, err = db.bridgeMessageExists(tx, msg.ID)
			if err != nil {
				return
			}
			if hasMessage {
				err = db.updateBridgeMessageContent(tx, msg.ID, msg.GetBridgeMessage().Content)
				if err != nil {
					return
				}
				continue
			}

			err = db.saveBridgeMessage(tx, msg.GetBridgeMessage(), msg.ID)
			if err != nil {
				return
			}
			parentMessageID := msg.GetBridgeMessage().ParentMessageID
			if parentMessageID != "" {
				err = db.findAndUpdateRepliedTo(tx, parentMessageID, msg.ID)
				if err != nil {
					return
				}
			}

		}
	}
	return
}

type insertPinMessagesQueries struct {
	selectStmt  string
	insertStmt  *sql.Stmt
	updateStmt  *sql.Stmt
	transaction *sql.Tx
}

func buildPinMessageQueries(tx *sql.Tx) (*insertPinMessagesQueries, error) {
	queries := &insertPinMessagesQueries{}
	// select
	queries.selectStmt = "SELECT clock_value FROM pin_messages WHERE id = ?"

	// insert
	const allInsertFields = `id, message_id, whisper_timestamp, chat_id, local_chat_id, clock_value, pinned, pinned_by`
	insertQuery := sqlutil.In("INSERT INTO pin_messages("+allInsertFields+") VALUES (%s)", strings.Count(allInsertFields, ",")+1)
	insertStmt, err := tx.Prepare(insertQuery)
	if err != nil {
		return nil, err
	}
	queries.insertStmt = insertStmt

	// update
	updateQuery := "UPDATE pin_messages SET pinned = ?, clock_value = ?, pinned_by = ? WHERE id = ?"
	updateStmt, err := tx.Prepare(updateQuery)
	if err != nil {
		insertStmt.Close()
		return nil, err
	}
	queries.updateStmt = updateStmt
	queries.transaction = tx
	return queries, nil
}

func (db sqlitePersistence) SavePinMessages(messages []*common.PinMessage) error {
	tx, err := db.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.savePinMessages(tx, messages); err != nil {
		return err
	}
	return tx.Commit()
}

func (db sqlitePersistence) savePinMessages(tx *sql.Tx, messages []*common.PinMessage) error {
	queries, err := buildPinMessageQueries(tx)
	if err != nil {
		return err
	}
	defer queries.updateStmt.Close()
	defer queries.insertStmt.Close()
	for _, message := range messages {
		if _, err := db.savePinMessage(message, queries); err != nil {
			return err
		}
	}
	return nil
}

func (db sqlitePersistence) savePinMessage(message *common.PinMessage, queries *insertPinMessagesQueries) (inserted bool, err error) {
	tx := queries.transaction
	selectQuery := queries.selectStmt
	updateStmt := queries.updateStmt
	insertStmt := queries.insertStmt

	row := tx.QueryRow(selectQuery, message.ID)
	var existingClock uint64
	switch err = row.Scan(&existingClock); err {
	case sql.ErrNoRows:
		// not found, insert new record
		allValues := []interface{}{
			message.ID,
			message.MessageId,
			message.WhisperTimestamp,
			message.ChatId,
			message.LocalChatID,
			message.Clock,
			message.Pinned,
			message.From,
		}
		_, err = insertStmt.Exec(allValues...)
		if err != nil {
			return
		}
		inserted = true
	case nil:
		// found, update if current message is more recent, otherwise skip
		if existingClock < message.Clock {
			// update
			_, err = updateStmt.Exec(message.Pinned, message.Clock, message.From, message.ID)
			if err != nil {
				return
			}
			inserted = true
		}

	default:
		return
	}

	return
}

func (db sqlitePersistence) SavePinMessage(message *common.PinMessage) (inserted bool, err error) {
	tx, err := db.db.BeginTx(context.Background(), nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	queries, err := buildPinMessageQueries(tx)
	if err != nil {
		return
	}
	defer func() {
		if err == nil {
			err = queries.transaction.Commit()
		} else {
			// don't shadow original error
			_ = queries.transaction.Rollback()
		}
		queries.updateStmt.Close()
		queries.insertStmt.Close()
	}()
	return db.savePinMessage(message, queries)
}

func (db sqlitePersistence) DeleteMessage(id string) error {
	_, err := db.db.Exec(`DELETE FROM user_messages WHERE id = ?`, id)

	if err != nil {
		return err
	}

	_, err = db.db.Exec("DELETE FROM pin_messages WHERE message_id = ?", id)

	return err
}

func (db sqlitePersistence) DeleteMessages(ids []string) (err error) {
	idsArgs := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		idsArgs = append(idsArgs, id)
	}

	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		err = errors.Join(err, tx.Rollback())
	}()

	_, err = tx.Exec(sqlutil.In("DELETE FROM user_messages WHERE id IN (%s)", len(ids)), idsArgs...)
	if err != nil {
		return err
	}

	_, err = tx.Exec(sqlutil.In("DELETE FROM pin_messages WHERE message_id IN (%s)", len(ids)), idsArgs...)

	return err
}

var ErrCommunityMessageScopeMismatch = errors.New("message does not belong to the requested community, chat and member")

const communityMemberMessagesScope = `FROM user_messages m
	INNER JOIN chats ch ON ch.id = m.local_chat_id
	WHERE ch.community_id = ? AND m.source = ? AND m.chat_id = ch.id`

type communityMemberDeleteAllClock struct {
	value    int64
	outgoing bool
}

// deleteCommunityMemberMessages skips out-of-scope targets so one stale or forged ID does not block valid deletions.
// Missing IDs are idempotent no-ops; an empty list selects all messages by the member.
func (db sqlitePersistence) deleteCommunityMemberMessages(member, communityID string, requested []*protobuf.DeleteCommunityMemberMessage, clock *communityMemberDeleteAllClock) (deleted []*protobuf.DeleteCommunityMemberMessage, replies []*common.Message, err error) {
	tx, err := db.db.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
		} else {
			err = errors.Join(err, tx.Rollback())
		}
		if err != nil {
			deleted, replies = nil, nil
		}
	}()

	deleteAll := len(requested) == 0
	if deleteAll {
		if clock != nil {
			// Acquire the write lock and advance the clock in the same transaction as the deletion.
			// Local operations allocate a newer clock even if the wall clock has not advanced.
			err = tx.QueryRow(`INSERT INTO community_member_delete_all_clocks (community_id, member_id, clock)
				VALUES (?, ?, ?)
				ON CONFLICT (community_id, member_id) DO UPDATE
				SET clock = max(excluded.clock, community_member_delete_all_clocks.clock + 1)
				WHERE ? OR excluded.clock > community_member_delete_all_clocks.clock
				RETURNING clock`, communityID, member, clock.value, clock.outgoing).Scan(&clock.value)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil, nil
			}
			if err != nil {
				return nil, nil, err
			}
		}
		rows, queryErr := tx.Query(`SELECT m.id, m.chat_id `+communityMemberMessagesScope, communityID, member)
		if queryErr != nil {
			return nil, nil, queryErr
		}
		for rows.Next() {
			message := &protobuf.DeleteCommunityMemberMessage{}
			if err = rows.Scan(&message.Id, &message.ChatId); err != nil {
				rows.Close()
				return nil, nil, err
			}
			deleted = append(deleted, message)
		}
		err = errors.Join(rows.Err(), rows.Close())
		if err != nil {
			return nil, nil, err
		}
	} else {
		seen := make(map[string]string, len(requested))
		conflicting := make(map[string]struct{})
		uniqueTargets := make([]*protobuf.DeleteCommunityMemberMessage, 0, len(requested))
		for _, target := range requested {
			if target == nil {
				continue
			}
			if chatID, ok := seen[target.Id]; ok {
				if chatID != target.ChatId {
					conflicting[target.Id] = struct{}{}
				}
				continue
			}
			seen[target.Id] = target.ChatId
			uniqueTargets = append(uniqueTargets, target)
		}
		scopeMismatch := len(conflicting) > 0
		missingTarget := false
		for _, target := range uniqueTargets {
			if _, conflict := conflicting[target.Id]; conflict {
				continue
			}
			var chatID, localChatID, author string
			var storedCommunity sql.NullString
			err = tx.QueryRow(`SELECT m.chat_id, m.local_chat_id, m.source, ch.community_id
				FROM user_messages m LEFT JOIN chats ch ON ch.id = m.local_chat_id
				WHERE m.id = ?`, target.Id).Scan(&chatID, &localChatID, &author, &storedCommunity)
			if errors.Is(err, sql.ErrNoRows) {
				err = nil
				missingTarget = true
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			if !storedCommunity.Valid || storedCommunity.String != communityID || chatID != localChatID || chatID != target.ChatId || author != member {
				scopeMismatch = true
				continue
			}
			deleted = append(deleted, &protobuf.DeleteCommunityMemberMessage{Id: target.Id, ChatId: chatID})
		}
		if scopeMismatch && len(deleted) == 0 && !missingTarget {
			return nil, nil, ErrCommunityMessageScopeMismatch
		}
	}

	deletedMessageIDs := make(map[string]struct{}, len(deleted))
	for _, message := range deleted {
		deletedMessageIDs[message.Id] = struct{}{}
	}
	appendSurvivingReplies := func(messages []*common.Message) {
		for _, message := range messages {
			if _, isDeleted := deletedMessageIDs[message.ID]; !isDeleted {
				replies = append(replies, message)
			}
		}
	}

	// Refresh replies before deleting their quoted messages. Batch ID-based requests to stay below
	// SQLite's bound-parameter limit; delete-all can use the scoped selection directly.
	if deleteAll && len(deleted) > 0 {
		rows, queryErr := tx.Query(db.buildMessagesQuery("WHERE m1.response_to IN (SELECT m.id "+communityMemberMessagesScope+")"), communityID, member)
		if queryErr != nil {
			return nil, nil, queryErr
		}
		updated, scanErr := getMessagesFromScanRows(db, rows, false)
		err = errors.Join(scanErr, rows.Err(), rows.Close())
		if err != nil {
			return nil, nil, err
		}
		appendSurvivingReplies(updated)
	} else if !deleteAll {
		const replyQueryBatchSize = 500
		for start := 0; start < len(deleted); start += replyQueryBatchSize {
			end := start + replyQueryBatchSize
			if end > len(deleted) {
				end = len(deleted)
			}
			batch := deleted[start:end]
			query := db.buildMessagesQuery(sqlutil.In("WHERE m1.response_to IN (%s)", len(batch)))
			args := make([]interface{}, 0, len(batch))
			for _, target := range batch {
				args = append(args, target.Id)
			}
			rows, queryErr := tx.Query(query, args...)
			if queryErr != nil {
				return nil, nil, queryErr
			}
			updated, scanErr := getMessagesFromScanRows(db, rows, false)
			err = errors.Join(scanErr, rows.Err(), rows.Close())
			if err != nil {
				return nil, nil, err
			}
			appendSurvivingReplies(updated)
		}
	}

	if deleteAll {
		_, err = tx.Exec(`DELETE FROM pin_messages WHERE message_id IN (SELECT m.id `+communityMemberMessagesScope+`)`, communityID, member)
		if err != nil {
			return nil, nil, err
		}
		_, err = tx.Exec(`DELETE FROM user_messages WHERE id IN (SELECT m.id `+communityMemberMessagesScope+`)`, communityID, member)
		if err != nil {
			return nil, nil, err
		}
		return deleted, replies, nil
	}

	for _, target := range deleted {
		// Each target was validated in this transaction, so remove all pin rows by message ID.
		_, err = tx.Exec(`DELETE FROM pin_messages WHERE message_id = ?`, target.Id)
		if err != nil {
			return nil, nil, err
		}
		_, err = tx.Exec(`DELETE FROM user_messages
			WHERE id = ? AND chat_id = ? AND local_chat_id = ? AND source = ?
			AND EXISTS (SELECT 1 FROM chats WHERE chats.id = user_messages.local_chat_id AND chats.community_id = ?)`,
			target.Id, target.ChatId, target.ChatId, member, communityID)
		if err != nil {
			return nil, nil, err
		}

	}
	return deleted, replies, nil
}

func (db sqlitePersistence) HideMessage(id string) error {
	_, err := db.db.Exec(`UPDATE user_messages SET hide = 1, seen = 1 WHERE id = ?`, id)
	return err
}

// SetHideOnMessage set the hide flag, but not the seen flag, as it's needed by the client to understand whether the count should be updated
func (db sqlitePersistence) SetHideOnMessage(id string) error {
	_, err := db.db.Exec(`UPDATE user_messages SET hide = 1 WHERE id = ?`, id)
	return err
}

func (db sqlitePersistence) DeleteMessagesByCommunityID(id string) error {
	return db.deleteMessagesByCommunityID(id)
}

func (db sqlitePersistence) deleteMessagesByCommunityID(id string) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	_, err = tx.Exec(`DELETE FROM user_messages WHERE community_id = ?`, id)
	if err != nil {
		return
	}

	_, err = tx.Exec(`DELETE FROM pin_messages WHERE community_id = ?`, id)

	return
}

func (db sqlitePersistence) DeleteMessagesByChatID(id string) error {
	return db.deleteMessagesByChatID(id, nil)
}

func (db sqlitePersistence) deleteMessagesByChatID(id string, tx *sql.Tx) (err error) {
	if tx == nil {
		tx, err = db.db.BeginTx(context.Background(), &sql.TxOptions{})
		if err != nil {
			return err
		}
		defer func() {
			if err == nil {
				err = tx.Commit()
				return
			}
			// don't shadow original error
			_ = tx.Rollback()
		}()
	}

	_, err = tx.Exec(`DELETE FROM user_messages WHERE local_chat_id = ?`, id)
	if err != nil {
		return
	}

	_, err = tx.Exec(`DELETE FROM pin_messages WHERE local_chat_id = ?`, id)

	return
}

func (db sqlitePersistence) deleteMessagesByChatIDAndClockValueLessThanOrEqual(id string, clock uint64, tx *sql.Tx) (unViewedMessages, unViewedMentions uint, err error) {
	if tx == nil {
		tx, err = db.db.BeginTx(context.Background(), &sql.TxOptions{})
		if err != nil {
			return 0, 0, err
		}
		defer func() {
			if err == nil {
				err = tx.Commit()
				return
			}
			// don't shadow original error
			_ = tx.Rollback()
		}()
	}

	_, err = tx.Exec(`DELETE FROM user_messages WHERE local_chat_id = ? AND clock_value <= ?`, id, clock)
	if err != nil {
		return
	}

	_, err = tx.Exec(`DELETE FROM pin_messages WHERE local_chat_id = ? AND clock_value <= ?`, id, clock)
	if err != nil {
		return
	}

	_, err = tx.Exec(
		`UPDATE chats
		   SET unviewed_message_count =
		   (SELECT COUNT(1)
		   FROM user_messages
		   WHERE local_chat_id = ? AND seen = 0 AND (thread_id IS NULL OR thread_id = '')),
		   unviewed_mentions_count =
		   (SELECT COUNT(1)
		   FROM user_messages
		   WHERE local_chat_id = ? AND seen = 0 AND (mentioned OR replied) AND (thread_id IS NULL OR thread_id = '')),
                   highlight = 0
		WHERE id = ?`, id, id, id)

	if err != nil {
		return 0, 0, err
	}

	err = tx.QueryRow(`SELECT unviewed_message_count, unviewed_mentions_count FROM chats
				WHERE id = ?`, id).Scan(&unViewedMessages, &unViewedMentions)

	return
}

func (db sqlitePersistence) MarkAllRead(chatID string, clock uint64) (seenCount, mentionedOrRepliedCount int64, err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	seenResult, err := tx.Exec(`UPDATE user_messages SET seen = 1 WHERE local_chat_id = ? AND seen = 0 AND clock_value <= ? AND not(mentioned) AND not(replied) AND (thread_id IS NULL OR thread_id = '')`, chatID, clock)
	if err != nil {
		return 0, 0, err
	}

	seen, err := seenResult.RowsAffected()
	if err != nil {
		return 0, 0, err
	}

	mentionedOrRepliedResult, err := tx.Exec(`UPDATE user_messages SET seen = 1 WHERE local_chat_id = ? AND seen = 0 AND clock_value <= ? AND (mentioned OR replied) AND (thread_id IS NULL OR thread_id = '')`, chatID, clock)
	if err != nil {
		return 0, 0, err
	}

	mentionedOrReplied, err := mentionedOrRepliedResult.RowsAffected()
	if err != nil {
		return 0, 0, err
	}

	_, err = tx.Exec(
		`UPDATE chats
		   SET unviewed_message_count = 0,
		   unviewed_mentions_count = 0,
                   highlight = 0
		WHERE id = ?`, chatID, chatID, chatID)

	if err != nil {
		return 0, 0, err
	}

	return (seen + mentionedOrReplied), mentionedOrReplied, nil
}

func (db sqlitePersistence) MarkThreadRead(chatID string, threadID string, clock uint64) (seenCount, mentionedOrRepliedCount int64, err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	seenResult, err := tx.Exec(`UPDATE user_messages SET seen = 1 WHERE local_chat_id = ? AND thread_id = ? AND seen = 0 AND clock_value <= ? AND not(mentioned) AND not(replied)`, chatID, threadID, clock)
	if err != nil {
		return 0, 0, err
	}

	seen, err := seenResult.RowsAffected()
	if err != nil {
		return 0, 0, err
	}

	mentionedOrRepliedResult, err := tx.Exec(`UPDATE user_messages SET seen = 1 WHERE local_chat_id = ? AND thread_id = ? AND seen = 0 AND clock_value <= ? AND (mentioned OR replied)`, chatID, threadID, clock)
	if err != nil {
		return 0, 0, err
	}

	mentionedOrReplied, err := mentionedOrRepliedResult.RowsAffected()
	if err != nil {
		return 0, 0, err
	}

	_, err = tx.Exec(`UPDATE threads SET read_messages_at_clock_value = MAX(read_messages_at_clock_value, ?) WHERE thread_id = ? AND chat_id = ?`, clock, threadID, chatID)
	if err != nil {
		return 0, 0, err
	}

	return (seen + mentionedOrReplied), mentionedOrReplied, nil
}

func (db sqlitePersistence) MarkAllReadMultiple(chatIDs []string) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	idsArgs := make([]interface{}, 0, len(chatIDs))
	for _, id := range chatIDs {
		idsArgs = append(idsArgs, id)
	}

	inVector := strings.Repeat("?, ", len(chatIDs)-1) + "?"

	q := "UPDATE user_messages SET seen = 1 WHERE local_chat_id IN (%s) AND seen != 1"
	q = fmt.Sprintf(q, inVector)
	_, err = tx.Exec(q, idsArgs...)
	if err != nil {
		return err
	}

	q = `UPDATE threads SET read_messages_at_clock_value = MAX(
		read_messages_at_clock_value,
		COALESCE((
			SELECT MAX(clock_value) FROM user_messages
			WHERE local_chat_id = threads.chat_id
				AND thread_id = threads.thread_id
				AND outgoing_status = ''
		), 0)
	) WHERE chat_id IN (%s)`
	q = fmt.Sprintf(q, inVector)
	_, err = tx.Exec(q, idsArgs...)
	if err != nil {
		return err
	}

	q = "UPDATE chats SET unviewed_mentions_count = 0, unviewed_message_count = 0, highlight = 0 WHERE id IN (%s)"
	q = fmt.Sprintf(q, inVector)
	_, err = tx.Exec(q, idsArgs...)
	return err
}

func (db sqlitePersistence) MarkMessagesSeen(chatID string, ids []string) (uint64, uint64, error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	idsArgs := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		idsArgs = append(idsArgs, id)
	}

	q := sqlutil.In("UPDATE user_messages SET seen = 1 WHERE NOT(seen) AND (mentioned OR replied) AND id IN (%s)", len(ids))
	_, err = tx.Exec(q, idsArgs...)
	if err != nil {
		return 0, 0, err
	}

	var countWithMentions uint64
	row := tx.QueryRow("SELECT changes();")
	if err := row.Scan(&countWithMentions); err != nil {
		return 0, 0, err
	}

	q = sqlutil.In("UPDATE user_messages SET seen = 1 WHERE NOT(seen) AND NOT(mentioned) AND NOT(replied) AND id IN (%s)", len(ids))
	_, err = tx.Exec(q, idsArgs...)
	if err != nil {
		return 0, 0, err
	}

	var countNoMentions uint64
	row = tx.QueryRow("SELECT changes();")
	if err := row.Scan(&countNoMentions); err != nil {
		return 0, 0, err
	}

	// Update denormalized count
	_, err = tx.Exec(
		`UPDATE chats
              	SET unviewed_message_count =
		   (SELECT COUNT(1)
		   FROM user_messages
		   WHERE local_chat_id = ? AND seen = 0 AND (thread_id IS NULL OR thread_id = '')),
		   unviewed_mentions_count =
		   (SELECT COUNT(1)
		   FROM user_messages
		   WHERE local_chat_id = ? AND seen = 0 AND (mentioned OR replied) AND (thread_id IS NULL OR thread_id = '')),
                   highlight = 0
		WHERE id = ?`, chatID, chatID, chatID)
	return countWithMentions + countNoMentions, countWithMentions, err
}

func (db sqlitePersistence) GetMessageIdsWithGreaterTimestamp(chatID string, threadID string, messageID string) ([]string, error) {
	var err error
	var rows *sql.Rows
	query := "SELECT id FROM user_messages WHERE local_chat_id = ? AND COALESCE(thread_id, '') = ? AND timestamp >= (SELECT timestamp FROM user_messages WHERE id = ?)"

	rows, err = db.db.Query(query, chatID, threadID, messageID)

	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string

	for rows.Next() {
		var messageID string
		err = rows.Scan(&messageID)
		if err != nil {
			return nil, err
		}
		ids = append(ids, messageID)
	}

	return ids, rows.Err()
}

func (db sqlitePersistence) MarkThreadMessageAsUnread(chatID, threadID, messageID string) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}()

	var timestamp uint64
	err = tx.QueryRow(`SELECT timestamp FROM user_messages WHERE local_chat_id = ? AND thread_id = ? AND id = ?`,
		chatID, threadID, messageID).Scan(&timestamp)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE user_messages SET seen = 1 WHERE local_chat_id = ? AND thread_id = ? AND seen = 0`,
		chatID, threadID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE user_messages SET seen = 0 WHERE local_chat_id = ? AND thread_id = ? AND timestamp >= ?`,
		chatID, threadID, timestamp)
	return err
}

func (db sqlitePersistence) MarkMessageAsUnread(chatID string, messageID string) (uint64, uint64, error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	// TODO : Reduce number of queries for getting (total unread messages, total messages with mention)
	// The function expected result is a pair (total unread messages, total messages with mention)
	// Currently a 2 step operation is needed to obtain this pair
	_, err = tx.Exec(`UPDATE user_messages SET seen = 1 WHERE local_chat_id = ? AND NOT(seen) AND (thread_id IS NULL OR thread_id = '')`, chatID)
	if err != nil {
		return 0, 0, err
	}

	_, err = tx.Exec(
		`UPDATE user_messages
			SET seen = 0
			WHERE local_chat_id = ?
			AND seen = 1
			AND (mentioned OR replied)
			AND (thread_id IS NULL OR thread_id = '')
			AND timestamp >= (SELECT timestamp FROM user_messages WHERE id = ?)`, chatID, messageID)
	if err != nil {
		return 0, 0, err
	}

	var countWithMentions uint64
	row := tx.QueryRow("SELECT changes();")
	if err := row.Scan(&countWithMentions); err != nil {
		return 0, 0, err
	}

	_, err = tx.Exec(
		`UPDATE user_messages
			SET seen = 0
			WHERE local_chat_id = ?
			AND seen = 1
			AND NOT(mentioned OR replied)
			AND (thread_id IS NULL OR thread_id = '')
			AND timestamp >= (SELECT timestamp FROM user_messages WHERE id = ?)`, chatID, messageID)
	if err != nil {
		return 0, 0, err
	}

	var countNoMentions uint64
	row = tx.QueryRow("SELECT changes();")
	if err := row.Scan(&countNoMentions); err != nil {
		return 0, 0, err
	}

	count := countWithMentions + countNoMentions

	_, err = tx.Exec(
		`UPDATE chats
            SET unviewed_message_count = ?, unviewed_mentions_count = ?,
			highlight = 0
			WHERE id = ?`, count, countWithMentions, chatID)

	return count, countWithMentions, err
}

func (db sqlitePersistence) UpdateMessageOutgoingStatus(id string, newOutgoingStatus string) error {
	_, err := db.db.Exec(`
		UPDATE user_messages
		SET outgoing_status = ?
		WHERE id = ? AND outgoing_status != ?
	`, newOutgoingStatus, id, common.OutgoingStatusDelivered)
	return err
}

// SetMessageExpired marks a message as failed, even a delivered one: its edit can
// fail. rawID is the raw message that failed, the message itself or its edit. It
// returns false if that one was sent in the meantime.
func (db sqlitePersistence) SetMessageExpired(id, rawID string) (bool, error) {
	result, err := db.db.Exec(`
		UPDATE user_messages SET outgoing_status = ?
		WHERE id = ? AND NOT EXISTS (SELECT 1 FROM raw_messages WHERE id = ? AND sent)`,
		common.OutgoingStatusExpired, id, rawID)
	if err != nil {
		return false, err
	}
	updated, err := result.RowsAffected()
	return updated > 0, err
}

// BlockContact updates a contact, deletes all the messages and 1-to-1 chat, updates the unread messages count and returns a map with the new count
func (db sqlitePersistence) BlockContact(contact *contacts.Contact, isDesktopFunc bool) ([]*Chat, error) {
	var chats []*Chat
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	if !isDesktopFunc {
		// Delete messages
		_, err = tx.Exec(
			`DELETE
			FROM user_messages
			WHERE source = ?`,
			contact.ID,
		)
		if err != nil {
			return nil, err
		}
	}

	// Update contact
	err = db.SaveContact(contact, tx)
	if err != nil {
		return nil, err
	}

	if !isDesktopFunc {
		// Delete one-to-one chat
		err = deleteChatRecord(tx, contact.ID)
	} else {
		err = clearChatThreadsCollapsed(tx, contact.ID)
	}
	if err != nil {
		return nil, err
	}

	// Recalculate denormalized fields
	_, err = tx.Exec(`
		UPDATE chats
		SET
			unviewed_message_count = (SELECT COUNT(1) FROM user_messages WHERE seen = 0 AND local_chat_id = chats.id AND (thread_id IS NULL OR thread_id = '')),
			unviewed_mentions_count = (SELECT COUNT(1) FROM user_messages WHERE seen = 0 AND local_chat_id = chats.id AND (mentioned OR replied) AND (thread_id IS NULL OR thread_id = ''))`)
	if err != nil {
		return nil, err
	}

	// return the updated chats
	chats, err = db.chats(tx)
	if err != nil {
		return nil, err
	}
	for _, c := range chats {
		var lastMessageID string
		row := tx.QueryRow(`SELECT id FROM user_messages WHERE local_chat_id = ? ORDER BY clock_value DESC LIMIT 1`, c.ID)
		switch err := row.Scan(&lastMessageID); err {

		case nil:
			message, err := db.messageByID(tx, lastMessageID)
			if err != nil {
				return nil, err
			}
			if message != nil {
				encodedMessage, err := json.Marshal(message)
				if err != nil {
					return nil, err
				}
				_, err = tx.Exec(`UPDATE chats SET last_message = ? WHERE id = ?`, encodedMessage, c.ID)
				if err != nil {
					return nil, err
				}
				c.LastMessage = message

			}

		case sql.ErrNoRows:
			// Reset LastMessage
			_, err = tx.Exec(`UPDATE chats SET last_message = NULL WHERE id = ?`, c.ID)
			if err != nil {
				return nil, err
			}
			c.LastMessage = nil
		default:
			return nil, err
		}
	}

	return chats, err
}

func (db sqlitePersistence) HasDiscordMessageAuthor(id string) (exists bool, err error) {
	err = db.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM discord_message_authors WHERE id = ?)`, id).Scan(&exists)
	return exists, err
}

func (db sqlitePersistence) HasDiscordMessageAuthorImagePayload(id string) (hasPayload bool, err error) {
	err = db.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM discord_message_authors WHERE id = ? AND avatar_image_payload NOT NULL)`, id).Scan(&hasPayload)
	return hasPayload, err
}

func (db sqlitePersistence) SaveDiscordMessageAuthor(author *protobuf.DiscordMessageAuthor) (err error) {
	stmt, err := db.db.Prepare(basicInsertDiscordMessageAuthorQuery)
	if err != nil {
		return
	}
	defer stmt.Close()
	_, err = stmt.Exec(
		author.GetId(),
		author.GetName(),
		author.GetDiscriminator(),
		author.GetNickname(),
		author.GetAvatarUrl(),
		author.GetAvatarImagePayload(),
	)
	return
}

func (db sqlitePersistence) SaveDiscordMessageAuthors(authors []*protobuf.DiscordMessageAuthor) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	stmt, err := tx.Prepare(basicInsertDiscordMessageAuthorQuery)
	if err != nil {
		return
	}
	defer stmt.Close()

	for _, author := range authors {
		_, err = stmt.Exec(
			author.GetId(),
			author.GetName(),
			author.GetDiscriminator(),
			author.GetNickname(),
			author.GetAvatarUrl(),
			author.GetAvatarImagePayload(),
		)
		if err != nil {
			return
		}
	}
	return
}

func (db sqlitePersistence) UpdateDiscordMessageAuthorImage(authorID string, payload []byte) (err error) {
	query := "UPDATE discord_message_authors SET avatar_image_payload = ? WHERE id = ?"
	stmt, err := db.db.Prepare(query)
	if err != nil {
		return
	}
	defer stmt.Close()
	_, err = stmt.Exec(payload, authorID)
	return
}

func (db sqlitePersistence) GetDiscordMessageAuthorImagePayloadByID(id string) ([]byte, error) {
	payload := make([]byte, 0)
	row := db.db.QueryRow("SELECT avatar_image_payload FROM discord_message_authors WHERE id = ?", id)
	err := row.Scan(&payload)
	return payload, err
}

func (db sqlitePersistence) GetDiscordMessageAuthorByID(id string) (*protobuf.DiscordMessageAuthor, error) {

	author := &protobuf.DiscordMessageAuthor{}

	row := db.db.QueryRow("SELECT id, name, discriminator, nickname, avatar_url FROM discord_message_authors WHERE id = ?", id)
	err := row.Scan(
		&author.Id,
		&author.Name,
		&author.Discriminator,
		&author.Nickname,
		&author.AvatarUrl)
	return author, err
}

func (db sqlitePersistence) SaveDiscordMessage(message *protobuf.DiscordMessage) (err error) {
	query := "INSERT OR REPLACE INTO discord_messages(id,type,timestamp,timestamp_edited,content,author_id, reference_message_id, reference_channel_id, reference_guild_id) VALUES (?,?,?,?,?,?,?,?,?)"
	stmt, err := db.db.Prepare(query)
	if err != nil {
		return
	}
	defer stmt.Close()
	_, err = stmt.Exec(
		message.GetId(),
		message.GetType(),
		message.GetTimestamp(),
		message.GetTimestampEdited(),
		message.GetContent(),
		message.Author.GetId(),
		message.Reference.GetMessageId(),
		message.Reference.GetChannelId(),
		message.Reference.GetGuildId(),
	)
	return
}

func (db sqlitePersistence) SaveDiscordMessages(messages []*protobuf.DiscordMessage) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	query := "INSERT OR REPLACE INTO discord_messages(id, author_id, type, timestamp, timestamp_edited, content, reference_message_id, reference_channel_id, reference_guild_id) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)"
	stmt, err := tx.Prepare(query)
	if err != nil {
		return
	}
	defer stmt.Close()

	for _, msg := range messages {
		_, err = stmt.Exec(
			msg.GetId(),
			msg.Author.GetId(),
			msg.GetType(),
			msg.GetTimestamp(),
			msg.GetTimestampEdited(),
			msg.GetContent(),
			msg.Reference.GetMessageId(),
			msg.Reference.GetChannelId(),
			msg.Reference.GetGuildId(),
		)
		if err != nil {
			return
		}
	}
	return
}

func (db sqlitePersistence) HasDiscordMessageAttachmentPayload(id string, messageID string) (hasPayload bool, err error) {
	err = db.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM discord_message_attachments WHERE id = ? AND discord_message_id = ? AND payload NOT NULL)`, id, messageID).Scan(&hasPayload)
	return hasPayload, err
}

func (db sqlitePersistence) SaveDiscordMessageAttachments(attachments []*protobuf.DiscordMessageAttachment) (err error) {
	tx, err := db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	stmt, err := tx.Prepare("INSERT OR REPLACE INTO discord_message_attachments(id,discord_message_id,url,file_name,file_size_bytes,payload, content_type) VALUES (?,?,?,?,?,?,?)")
	if err != nil {
		return
	}
	defer stmt.Close()
	if err != nil {
		return
	}

	for _, attachment := range attachments {
		_, err = stmt.Exec(
			attachment.GetId(),
			attachment.GetMessageId(),
			attachment.GetUrl(),
			attachment.GetFileName(),
			attachment.GetFileSizeBytes(),
			attachment.GetPayload(),
			attachment.GetContentType(),
		)
		if err != nil {
			return
		}
	}
	return
}

func (db sqlitePersistence) SaveEmojiReaction(emojiReaction *EmojiReaction) (err error) {
	query := "INSERT INTO emoji_reactions(id,clock_value,source,emoji_id,message_id,chat_id,local_chat_id,retracted,emoji) VALUES (?,?,?,?,?,?,?,?,?)"
	stmt, err := db.db.Prepare(query)
	if err != nil {
		return
	}
	defer stmt.Close()
	_, err = stmt.Exec(
		emojiReaction.ID(),
		emojiReaction.Clock,
		emojiReaction.From,
		emojiReaction.Type,
		emojiReaction.MessageId,
		emojiReaction.ChatId,
		emojiReaction.LocalChatID,
		emojiReaction.Retracted,
		emojiReaction.Emoji,
	)

	return
}

func (db sqlitePersistence) EmojiReactionByID(id string) (*EmojiReaction, error) {
	row := db.db.QueryRow(
		`SELECT
			    clock_value,
			    source,
			    emoji_id,
			    message_id,
			    chat_id,
			    local_chat_id,
			    retracted,
				emoji
			FROM
				emoji_reactions
			WHERE
				emoji_reactions.id = ?
		`, id)

	emojiReaction := NewEmojiReaction()
	err := row.Scan(&emojiReaction.Clock,
		&emojiReaction.From,
		&emojiReaction.Type,
		&emojiReaction.MessageId,
		&emojiReaction.ChatId,
		&emojiReaction.LocalChatID,
		&emojiReaction.Retracted,
		&emojiReaction.Emoji,
	)

	switch err {
	case sql.ErrNoRows:
		return nil, common.ErrRecordNotFound
	case nil:
		return emojiReaction, nil
	default:
		return nil, err
	}
}

func (db sqlitePersistence) SaveInvitation(invitation *GroupChatInvitation) (err error) {
	query := "INSERT INTO group_chat_invitations(id,source,chat_id,message,state,clock) VALUES (?,?,?,?,?,?)"
	stmt, err := db.db.Prepare(query)
	if err != nil {
		return
	}
	defer stmt.Close()
	_, err = stmt.Exec(
		invitation.ID(),
		invitation.From,
		invitation.ChatId,
		invitation.IntroductionMessage,
		invitation.State,
		invitation.Clock,
	)

	return
}

func (db sqlitePersistence) GetGroupChatInvitations() (rst []*GroupChatInvitation, err error) {

	tx, err := db.db.Begin()
	if err != nil {
		return
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		_ = tx.Rollback()
	}()

	bRows, err := tx.Query(`SELECT
			    source,
			    chat_id,
			    message,
			    state,
			    clock
			FROM
				group_chat_invitations`)
	if err != nil {
		return
	}
	defer bRows.Close()
	for bRows.Next() {
		invitation := GroupChatInvitation{}
		err = bRows.Scan(
			&invitation.From,
			&invitation.ChatId,
			&invitation.IntroductionMessage,
			&invitation.State,
			&invitation.Clock)
		if err != nil {
			return nil, err
		}
		rst = append(rst, &invitation)
	}

	return rst, nil
}

func (db sqlitePersistence) InvitationByID(id string) (*GroupChatInvitation, error) {
	row := db.db.QueryRow(
		`SELECT
			    source,
			    chat_id,
			    message,
			    state,
			    clock
			FROM
				group_chat_invitations
			WHERE
				group_chat_invitations.id = ?
		`, id)

	chatInvitations := NewGroupChatInvitation()
	err := row.Scan(&chatInvitations.From,
		&chatInvitations.ChatId,
		&chatInvitations.IntroductionMessage,
		&chatInvitations.State,
		&chatInvitations.Clock,
	)

	switch err {
	case sql.ErrNoRows:
		return nil, common.ErrRecordNotFound
	case nil:
		return chatInvitations, nil
	default:
		return nil, err
	}
}

// ClearHistory deletes all the messages for a chat and updates it's values
func (db sqlitePersistence) ClearHistory(chat *Chat, currentClockValue uint64) (err error) {
	var tx *sql.Tx

	tx, err = db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return
	}

	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()
	err = db.clearHistory(chat, currentClockValue, tx, false)

	return
}

func (db sqlitePersistence) ClearHistoryFromSyncMessage(chat *Chat, currentClockValue uint64) (err error) {
	var tx *sql.Tx

	tx, err = db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return
	}

	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()
	err = db.clearHistoryFromSyncMessage(chat, currentClockValue, tx)

	return
}

// Deactivate chat sets a chat as inactive and clear its history
func (db sqlitePersistence) DeactivateChat(chat *Chat, currentClockValue uint64, doClearHistory bool) (err error) {
	var tx *sql.Tx

	tx, err = db.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return
	}

	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()
	err = db.deactivateChat(chat, currentClockValue, tx, doClearHistory)

	return
}

func (db sqlitePersistence) deactivateChat(chat *Chat, currentClockValue uint64, tx *sql.Tx, doClearHistory bool) error {
	chat.Active = false
	err := db.saveChat(tx, *chat)
	if err != nil {
		return err
	}

	if !doClearHistory {
		return nil
	}
	return db.clearHistory(chat, currentClockValue, tx, true)
}

func (db sqlitePersistence) SaveDelete(deleteMessage *DeleteMessage) error {
	_, err := db.db.Exec(`INSERT INTO user_messages_deletes (clock, chat_id, message_id, source, id) VALUES(?,?,?,?,?)`, deleteMessage.Clock, deleteMessage.ChatId, deleteMessage.MessageId, deleteMessage.From, deleteMessage.ID)
	return err
}

func (db sqlitePersistence) GetDeletes(messageID string, from string) ([]*DeleteMessage, error) {
	rows, err := db.db.Query(`SELECT clock, chat_id, message_id, source, id FROM user_messages_deletes WHERE message_id = ? AND source = ? ORDER BY CLOCK DESC`, messageID, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []*DeleteMessage
	for rows.Next() {
		d := NewDeleteMessage()
		err := rows.Scan(&d.Clock, &d.ChatId, &d.MessageId, &d.From, &d.ID)
		if err != nil {
			return nil, err
		}
		messages = append(messages, d)
	}
	return messages, nil
}

func (db sqlitePersistence) SaveOrUpdateDeleteForMeMessage(deleteForMeMessage *protobuf.SyncDeleteForMeMessage) error {
	_, err := db.db.Exec(`INSERT OR REPLACE INTO user_messages_deleted_for_mes (clock, message_id)
    SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM user_messages_deleted_for_mes WHERE message_id = ? AND clock >= ?)`,
		deleteForMeMessage.Clock, deleteForMeMessage.MessageId, deleteForMeMessage.MessageId, deleteForMeMessage.Clock)
	return err
}

func (db sqlitePersistence) GetDeleteForMeMessagesByMessageID(messageID string) ([]*protobuf.SyncDeleteForMeMessage, error) {
	rows, err := db.db.Query(`SELECT clock, message_id FROM user_messages_deleted_for_mes WHERE message_id = ?`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []*protobuf.SyncDeleteForMeMessage
	for rows.Next() {
		d := &protobuf.SyncDeleteForMeMessage{}
		err := rows.Scan(&d.Clock, &d.MessageId)
		if err != nil {
			return nil, err
		}
		messages = append(messages, d)
	}
	return messages, nil
}

func (db sqlitePersistence) GetDeleteForMeMessages() ([]*protobuf.SyncDeleteForMeMessage, error) {
	rows, err := db.db.Query(`SELECT clock, message_id FROM user_messages_deleted_for_mes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []*protobuf.SyncDeleteForMeMessage
	for rows.Next() {
		d := &protobuf.SyncDeleteForMeMessage{}
		err := rows.Scan(&d.Clock, &d.MessageId)
		if err != nil {
			return nil, err
		}
		messages = append(messages, d)
	}
	return messages, nil
}

func (db sqlitePersistence) SaveEdit(editMessage *EditMessage) error {
	if editMessage == nil {
		return nil
	}

	_, err := db.db.Exec(`INSERT INTO user_messages_edits (clock, chat_id, message_id, text, source, id, unfurled_links, unfurled_status_links) VALUES(?,?,?,?,?,?,?,?)`, editMessage.Clock, editMessage.ChatId, editMessage.MessageId, editMessage.Text, editMessage.From, editMessage.ID, pq.Array(editMessage.UnfurledLinks), editMessage.UnfurledStatusLinks)
	return err
}

func (db sqlitePersistence) GetEdits(messageID string, from string) ([]*EditMessage, error) {
	rows, err := db.db.Query(`SELECT clock, chat_id, message_id, source, text, id, unfurled_links, unfurled_status_links FROM user_messages_edits WHERE message_id = ? AND source = ? ORDER BY CLOCK DESC`, messageID, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []*EditMessage
	for rows.Next() {
		e := NewEditMessage()
		err := rows.Scan(&e.Clock, &e.ChatId, &e.MessageId, &e.From, &e.Text, &e.ID, pq.Array(&e.UnfurledLinks), &e.UnfurledStatusLinks)
		if err != nil {
			return nil, err
		}
		messages = append(messages, e)

	}
	return messages, nil
}

func (db sqlitePersistence) clearHistory(chat *Chat, currentClockValue uint64, tx *sql.Tx, deactivate bool) error {
	// Set deleted at clock value if it's not a public chat so that
	// old messages will be discarded, or if it's a straight clear history
	if !deactivate || (!chat.Public() && !chat.ProfileUpdates() && !chat.Timeline()) {
		if chat.LastMessage != nil && chat.LastMessage.Clock != 0 {
			chat.DeletedAtClockValue = chat.LastMessage.Clock
		}
		chat.DeletedAtClockValue = currentClockValue
	}

	// Reset synced-to/from
	syncedTo := uint32(currentClockValue / 1000)
	chat.SyncedTo = syncedTo
	chat.SyncedFrom = 0

	chat.LastMessage = nil
	chat.UnviewedMessagesCount = 0
	chat.UnviewedMentionsCount = 0
	chat.Highlight = true

	err := db.deleteMessagesByChatID(chat.ID, tx)
	if err != nil {
		return err
	}

	err = db.saveChat(tx, *chat)
	return err
}

func (db sqlitePersistence) clearHistoryFromSyncMessage(chat *Chat, clearedAt uint64, tx *sql.Tx) error {
	chat.DeletedAtClockValue = clearedAt

	// Reset synced-to/from
	syncedTo := uint32(clearedAt / 1000)
	chat.SyncedTo = syncedTo
	chat.SyncedFrom = 0

	unViewedMessagesCount, unViewedMentionsCount, err := db.deleteMessagesByChatIDAndClockValueLessThanOrEqual(chat.ID, clearedAt, tx)
	if err != nil {
		return err
	}

	chat.UnviewedMessagesCount = unViewedMessagesCount
	chat.UnviewedMentionsCount = unViewedMentionsCount

	if chat.LastMessage != nil && chat.LastMessage.Clock <= clearedAt {
		chat.LastMessage = nil
	}

	err = db.saveChat(tx, *chat)
	return err
}

func (db sqlitePersistence) SetContactRequestState(id string, state common.ContactRequestState) error {
	_, err := db.db.Exec(`UPDATE user_messages SET contact_request_state = ? WHERE id = ?`, state, id)
	return err
}

func getUpdatedChatMessagePayload(originalMessage *protobuf.DiscordMessage, attachmentMessage *protobuf.DiscordMessage) *protobuf.ChatMessage_DiscordMessage {
	originalMessage.Attachments = append(originalMessage.Attachments, attachmentMessage.Attachments...)
	return &protobuf.ChatMessage_DiscordMessage{
		DiscordMessage: originalMessage,
	}
}

func getMessageFromScanRows(db sqlitePersistence, rows *sql.Rows) (*common.Message, error) {
	var msg *common.Message

	for rows.Next() {
		// There's a possibility of multiple rows per message if the
		// message has a discordMessage and the discordMessage has multiple
		// attachments
		//
		// Hence, we make sure we're aggregating all attachments on a single
		// common.Message
		message := common.NewMessage()
		err := db.tableUserMessagesScanAllFields(rows, message)
		if err != nil {
			return nil, err
		}

		if msg == nil {
			msg = message
		} else if discordMessage := msg.GetDiscordMessage(); discordMessage != nil {
			msg.Payload = getUpdatedChatMessagePayload(discordMessage, message.GetDiscordMessage())
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, common.ErrRecordNotFound
	}
	return msg, nil
}

type HasClocks interface {
	GetClock(i int) uint64
}

func SortByClock(msgs HasClocks) {
	sort.Slice(msgs, func(i, j int) bool {
		return msgs.GetClock(j) < msgs.GetClock(i)
	})
}

func getMessagesFromScanRows(db sqlitePersistence, rows *sql.Rows, withCursor bool) ([]*common.Message, error) {
	messageIdx := make(map[string]*common.Message, 0)
	var messages common.Messages
	for rows.Next() {
		// There's a possibility of multiple rows per message if the
		// message has a discordMessage and the discordMessage has multiple
		// attachments
		//
		// Hence, we make sure we're aggregating all attachments on a single
		// common.Message
		message := common.NewMessage()

		if withCursor {
			var cursor string
			if err := db.tableUserMessagesScanAllFields(rows, message, &cursor); err != nil {
				return nil, err
			}
		} else {
			if err := db.tableUserMessagesScanAllFields(rows, message); err != nil {
				return nil, err
			}
		}

		if msg, ok := messageIdx[message.ID]; !ok {
			messageIdx[message.ID] = message
			messages = append(messages, message)
		} else if discordMessage := msg.GetDiscordMessage(); discordMessage != nil {
			msg.Payload = getUpdatedChatMessagePayload(discordMessage, message.GetDiscordMessage())
		}
	}

	SortByClock(messages)

	return messages, nil
}

func getMessagesAndCursorsFromScanRows(db sqlitePersistence, rows *sql.Rows) ([]*common.Message, []string, error) {

	var cursors []string
	var messages common.Messages
	messageIdx := make(map[string]*common.Message, 0)
	for rows.Next() {
		// There's a possibility of multiple rows per message if the
		// message has a discordMessage and the discordMessage has multiple
		// attachments
		//
		// Hence, we make sure we're aggregating all attachments on a single
		// common.Message

		var cursor string
		message := common.NewMessage()
		if err := db.tableUserMessagesScanAllFields(rows, message, &cursor); err != nil {
			return nil, nil, err
		}

		if msg, ok := messageIdx[message.ID]; !ok {
			messageIdx[message.ID] = message
			cursors = append(cursors, cursor)
			messages = append(messages, message)
		} else if discordMessage := msg.GetDiscordMessage(); discordMessage != nil {
			msg.Payload = getUpdatedChatMessagePayload(discordMessage, message.GetDiscordMessage())
		}
	}

	SortByClock(messages)

	return messages, cursors, nil
}

func getPinnedMessagesAndCursorsFromScanRows(db sqlitePersistence, rows *sql.Rows) ([]*common.PinnedMessage, []string, error) {

	var cursors []string
	var messages common.PinnedMessages
	messageIdx := make(map[string]*common.PinnedMessage, 0)

	for rows.Next() {
		var (
			pinnedAt uint64
			cursor   string
		)
		message := common.NewMessage()
		if err := db.tableUserMessagesScanAllFields(rows, message, &pinnedAt, &cursor); err != nil {
			return nil, nil, err
		}
		if msg, ok := messageIdx[message.ID]; !ok {
			pinnedMessage := &common.PinnedMessage{
				Message:  message,
				PinnedAt: pinnedAt,
				PinnedBy: message.PinnedBy,
			}
			messageIdx[message.ID] = pinnedMessage
			messages = append(messages, pinnedMessage)
			cursors = append(cursors, cursor)
		} else if discordMessage := msg.Message.GetDiscordMessage(); discordMessage != nil {
			msg.Message.Payload = getUpdatedChatMessagePayload(discordMessage, message.GetDiscordMessage())
		}
	}

	SortByClock(messages)

	return messages, cursors, nil
}

func (db sqlitePersistence) saveBridgeMessage(tx *sql.Tx, message *protobuf.BridgeMessage, userMessageID string) (err error) {
	query := "INSERT INTO bridge_messages(user_messages_id,bridge_name,user_name,user_avatar,user_id,content,message_id,parent_message_id) VALUES (?,?,?,?,?,?,?,?)"
	stmt, err := tx.Prepare(query)
	if err != nil {
		return
	}
	defer stmt.Close()
	_, err = stmt.Exec(
		userMessageID,
		message.GetBridgeName(),
		message.GetUserName(),
		message.GetUserAvatar(),
		message.GetUserID(),
		message.GetContent(),
		message.GetMessageID(),
		message.GetParentMessageID(),
	)
	return
}

func (db sqlitePersistence) GetCommunityMemberMessagesToDelete(member string, communityID string) ([]*protobuf.DeleteCommunityMemberMessage, error) {
	rows, err := db.db.Query(`SELECT m.id, m.chat_id `+communityMemberMessagesScope, communityID, member)

	if err != nil {
		return nil, err
	}

	defer rows.Close()

	result := []*protobuf.DeleteCommunityMemberMessage{}

	for rows.Next() {
		removeMsgsInfo := &protobuf.DeleteCommunityMemberMessage{}
		err = rows.Scan(&removeMsgsInfo.Id, &removeMsgsInfo.ChatId)
		if err != nil {
			return nil, err
		}
		result = append(result, removeMsgsInfo)
	}

	return result, nil
}

func (db sqlitePersistence) FindStatusMessageIDForBridgeMessageID(messageID string) (string, error) {
	rows, err := db.db.Query(`SELECT user_messages_id FROM bridge_messages WHERE message_id = ?`, messageID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	if rows.Next() {
		var statusMessageID string
		err = rows.Scan(&statusMessageID)
		if err != nil {
			return "", err
		}
		return statusMessageID, nil
	}
	return "", nil
}

func (db sqlitePersistence) updateStatusMessagesWithResponse(tx *sql.Tx, statusMessagesToUpdate []string, responseValue string) error {
	stmt, err := tx.Prepare(sqlutil.In("UPDATE user_messages SET response_to = ? WHERE id IN (%s)", len(statusMessagesToUpdate)))
	if err != nil {
		return err
	}
	defer stmt.Close()

	args := make([]interface{}, 0, len(statusMessagesToUpdate)+1)
	args = append(args, responseValue)
	for _, msgToUpdate := range statusMessagesToUpdate {
		args = append(args, msgToUpdate)
	}
	_, err = stmt.Exec(args...)
	return err
}

func (db sqlitePersistence) bridgeMessageExists(tx *sql.Tx, userMessageID string) (exists bool, err error) {
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM bridge_messages WHERE user_messages_id = ?)`, userMessageID).Scan(&exists)
	return exists, err
}

func (db sqlitePersistence) updateBridgeMessageContent(tx *sql.Tx, userMessageID string, content string) error {
	sql := "UPDATE bridge_messages SET content = ? WHERE user_messages_id = ?"
	stmt, err := tx.Prepare(sql)
	if err != nil {
		return err
	}
	defer stmt.Close()

	_, err = stmt.Exec(content, userMessageID)
	return err
}

func (db sqlitePersistence) findAndUpdateRepliedTo(tx *sql.Tx, discordParentMessageID string, statusMessageID string) error {
	return db.updateStatusMessagesWithResponse(tx, []string{statusMessageID}, discordParentMessageID)
}

func (db sqlitePersistence) GetCommunityMemberAllMessages(member string, communityID string) ([]*common.Message, error) {
	additionalRequestData := "INNER JOIN chats AS ch ON ch.id = m1.chat_id AND ch.community_id = ? WHERE m1.source = ?"
	query := db.buildMessagesQueryWithAdditionalFields("", additionalRequestData)

	rows, err := db.db.Query(query, communityID, member)

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return []*common.Message{}, nil
		}

		return nil, err
	}

	return getMessagesFromScanRows(db, rows, false)
}
