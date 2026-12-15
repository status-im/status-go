package protocol

import (
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/protocol/contacts"
)

// queueENSVerification records the ENS name a contact claims. The name counts as
// verified only once the verifier has confirmed it on-chain.
func (m *Messenger) queueENSVerification(contact *contacts.Contact, ensName string, clock uint64) {
	m.ensMu.Lock()
	defer m.ensMu.Unlock()
	m.queueENSVerificationLocked(contact, ensName, clock)
}

func (m *Messenger) queueENSVerificationLocked(contact *contacts.Contact, ensName string, clock uint64) {
	if m.ensVerifier == nil {
		contact.EnsName = ensName
		contact.ENSVerified = false
		return
	}

	record, err := m.ensVerifier.Add(contact.ID, ensName, clock)
	if err != nil {
		m.logger.Warn("failed to queue ENS verification", zap.Error(err))
		return
	}
	if record == nil || record.Name == "" {
		contact.EnsName = ensName
		contact.ENSVerified = false
		return
	}
	contact.EnsName = record.Name
	contact.ENSVerified = record.Verified
}

// claimENSName handles a contact claiming an ENS name and reports whether the
// contact changed. Claiming an unverified name again can get it verified again.
func (m *Messenger) claimENSName(contact *contacts.Contact, ensName string, clock uint64) bool {
	m.ensMu.Lock()
	defer m.ensMu.Unlock()
	if ensName == "" || (contact.EnsName == ensName && contact.ENSVerified) {
		return false
	}
	name, verified := contact.EnsName, contact.ENSVerified
	m.queueENSVerificationLocked(contact, ensName, clock)
	return contact.EnsName != name || contact.ENSVerified != verified
}

// withdrawENSName handles a contact that no longer claims an ENS name.
func (m *Messenger) withdrawENSName(contact *contacts.Contact, clock uint64) {
	m.ensMu.Lock()
	defer m.ensMu.Unlock()
	contact.EnsName = ""
	contact.ENSVerified = false
	if m.ensVerifier == nil {
		return
	}
	if err := m.ensVerifier.WithdrawClaim(contact.ID, clock); err != nil {
		m.logger.Warn("failed to withdraw ENS name", zap.Error(err))
	}
}
