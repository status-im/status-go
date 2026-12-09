package transport

import (
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"io/ioutil"
	"os"
	"testing"

	_ "github.com/mutecomm/go-sqlcipher/v4"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/testutils"
)

type testKeysPersistence struct {
	keys map[string][]byte
}

func newTestKeysPersistence() *testKeysPersistence {
	return &testKeysPersistence{keys: make(map[string][]byte)}
}

func (s *testKeysPersistence) Add(chatID string, key []byte) error {
	s.keys[chatID] = key
	return nil
}

func (s *testKeysPersistence) All() (map[string][]byte, error) {
	return s.keys, nil
}

func TestFiltersManagerSuite(t *testing.T) {
	suite.Run(t, new(FiltersManagerSuite))
}

type FiltersManagerSuite struct {
	suite.Suite
	chats   *FiltersManager
	dbPath  string
	manager []*testKey
	logger  *zap.Logger
}

type testKey struct {
	privateKey       *ecdsa.PrivateKey
	partitionedTopic int
}

func (t *testKey) publicKeyString() string {
	return hex.EncodeToString(crypto.FromECDSAPub(&t.privateKey.PublicKey))
}

func newTestKey(privateKey string, partitionedTopic int) (*testKey, error) {
	key, err := crypto.HexToECDSA(privateKey)
	if err != nil {
		return nil, err
	}

	return &testKey{
		privateKey:       key,
		partitionedTopic: partitionedTopic,
	}, nil
}

func (s *FiltersManagerSuite) SetupTest() {
	s.logger = testutils.MustCreateTestLogger()

	keyStrs := []string{
		"c6cbd7d76bc5baca530c875663711b947efa6a86a900a9e8645ce32e5821484e",
		"d51dd64ad19ea84968a308dca246012c00d2b2101d41bce740acd1c650acc509",
	}
	keyTopics := []int{4490, 3991}

	dbFile, err := ioutil.TempFile(os.TempDir(), "filter")
	s.Require().NoError(err)
	s.dbPath = dbFile.Name()

	for i, k := range keyStrs {
		testKey, err := newTestKey(k, keyTopics[i])
		s.Require().NoError(err)
		s.manager = append(s.manager, testKey)
	}

	keysPersistence := newTestKeysPersistence()

	s.chats, err = NewFiltersManager(keysPersistence, s.manager[0].privateKey, s.logger)
	s.Require().NoError(err)
}

func (s *FiltersManagerSuite) TearDownTest() {
	os.Remove(s.dbPath)
	_ = s.logger.Sync()
}

func (s *FiltersManagerSuite) TestPartitionedTopicWithDiscoveryDisabled() {
	_, err := s.chats.Init(nil, nil)
	s.Require().NoError(err)

	s.Require().Equal(3, len(s.chats.filters), "It creates three filters")
	s.assertRequiredFilters()
}

func (s *FiltersManagerSuite) TestStoreNodeFetchFilterHasIndependentOwnership() {
	const chatID = "community"
	const pubsubTopic = "/waku/2/rs/16/32"

	joinedFilter, err := s.chats.LoadPublic(chatID, pubsubTopic)
	s.Require().NoError(err)

	fetchFilter, err := s.chats.LoadStoreNodeFetch(chatID, pubsubTopic)
	s.Require().NoError(err)

	s.Require().NotEqual(joinedFilter.FilterID, fetchFilter.FilterID)
	s.Require().NotEqual(joinedFilter.ChatID, fetchFilter.ChatID)
	s.Require().Equal(chatID, fetchFilter.MetricsChatID)
	s.Require().Equal(joinedFilter.ContentTopic, fetchFilter.ContentTopic)
	s.Require().True(fetchFilter.Ephemeral)
	s.Require().Same(fetchFilter, s.chats.FilterByChatID(fetchFilter.ChatID))
	s.Require().Same(joinedFilter, s.chats.FilterByChatID(chatID))

	joinedKey, ok := s.chats.SymKey(joinedFilter.FilterID)
	s.Require().True(ok)
	fetchKey, ok := s.chats.SymKey(fetchFilter.FilterID)
	s.Require().True(ok)
	s.Require().Equal(joinedKey, fetchKey)

	s.Require().NoError(s.chats.Remove(fetchFilter))
	s.Require().Nil(s.chats.FilterByChatID(fetchFilter.ChatID))
	s.Require().Same(joinedFilter, s.chats.FilterByChatID(chatID))
}

func (s *FiltersManagerSuite) assertRequiredFilters() {
	partitionedTopic := fmt.Sprintf("contact-discovery-%d", s.manager[0].partitionedTopic)
	personalDiscoveryTopic := fmt.Sprintf("contact-discovery-%s", s.manager[0].publicKeyString())
	contactCodeTopic := ContactCodeTopic(&s.manager[0].privateKey.PublicKey)

	personalDiscoveryFilter := s.chats.filters[personalDiscoveryTopic]
	s.Require().NotNil(personalDiscoveryFilter, "It adds the discovery filter")
	s.Require().True(personalDiscoveryFilter.Listen)

	contactCodeFilter := s.chats.filters[contactCodeTopic]
	s.Require().NotNil(contactCodeFilter, "It adds the contact code filter")
	s.Require().True(contactCodeFilter.Listen)

	partitionedFilter := s.chats.filters[partitionedTopic]
	s.Require().NotNil(partitionedFilter, "It adds the partitioned filter")
	s.Require().True(partitionedFilter.Listen)
}
