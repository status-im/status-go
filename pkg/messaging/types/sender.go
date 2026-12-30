package types

import "crypto/ecdsa"

type SendPublicParams struct {
	Sender              *ecdsa.PublicKey
	Payload             []byte
	PubsubTopic         string
	ContentTopic        string
	SkipEncryptionLayer bool
	Ephemeral           bool
	Priority            *MessagePriority
	HashRatchet         *SendPublicHashRatchetParams
	CommunityPublicKey  *ecdsa.PublicKey
	CommunityID         string
	// SkipSDS sends the payload without the SDS wrapper, so it is neither added
	// to the channel's causal history nor carries one.
	SkipSDS bool
}

type SendPublicHashRatchetParams struct {
	Encrypt   bool
	GroupID   []byte
	KeyExType CommKeyExMsgType
	Members   []*ecdsa.PublicKey
}

type SendPrivateParams struct {
	Sender                      *ecdsa.PrivateKey
	Recipient                   *ecdsa.PublicKey
	Payload                     []byte
	PubsubTopic                 string
	WithReliability             bool
	TrackRecipientInstallations bool
	TrackSelfDelivery           bool
	SendWithDH                  bool
	SkipEncryptionLayer         bool
	SendOnPersonalTopic         bool
	HashRatchetGroupID          []byte
}

type MessagePriority = int

var (
	LowPriority    MessagePriority = 0
	NormalPriority MessagePriority = 1
	HighPriority   MessagePriority = 2
)

type CommKeyExMsgType uint8

const (
	KeyExMsgNone  CommKeyExMsgType = 0
	KeyExMsgReuse CommKeyExMsgType = 1
	KeyExMsgRekey CommKeyExMsgType = 2
)
