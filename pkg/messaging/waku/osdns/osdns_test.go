package osdns

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

func answer(t *testing.T, rcode dnsmessage.RCode, add func(b *dnsmessage.Builder)) []byte {
	name := dnsmessage.MustNewName("boot.example.org.")
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{Response: true, RCode: rcode})
	require.NoError(t, b.StartQuestions())
	require.NoError(t, b.Question(dnsmessage.Question{Name: name, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET}))
	require.NoError(t, b.StartAnswers())
	if add != nil {
		add(&b)
	}
	msg, err := b.Finish()
	require.NoError(t, err)
	return msg
}

func TestParseTXTJoinsTheStringsOfEachRecord(t *testing.T) {
	name := dnsmessage.MustNewName("boot.example.org.")
	msg := answer(t, dnsmessage.RCodeSuccess, func(b *dnsmessage.Builder) {
		h := dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET}
		require.NoError(t, b.CNAMEResource(h, dnsmessage.CNAMEResource{CNAME: name}))
		require.NoError(t, b.TXTResource(h, dnsmessage.TXTResource{TXT: []string{"enrtree-root:v1 e=", "ABC"}}))
		require.NoError(t, b.TXTResource(h, dnsmessage.TXTResource{TXT: []string{"second"}}))
	})

	records, err := parseTXT(msg)
	require.NoError(t, err)
	require.Equal(t, []string{"enrtree-root:v1 e=ABC", "second"}, records)
}

func TestParseTXTReportsAFailedLookup(t *testing.T) {
	_, err := parseTXT(answer(t, dnsmessage.RCodeNameError, nil))
	require.Error(t, err)
}

func TestSplitTXTRecordsJoinsEachRecordsStrings(t *testing.T) {
	first := []byte("\x05hello\x05 dns!")
	second := []byte("\x03abc")
	buf := append([]byte{0, byte(len(first))}, first...)
	buf = append(buf, 0, byte(len(second)))
	buf = append(buf, second...)

	records, err := splitTXTRecords(buf)
	require.NoError(t, err)
	require.Equal(t, []string{"hello dns!", "abc"}, records)
}

func TestSplitTXTRecordsRejectsATruncatedList(t *testing.T) {
	_, err := splitTXTRecords([]byte{0, 9, 3, 'a', 'b', 'c'})
	require.Error(t, err)

	_, err = splitTXTRecords([]byte{0, 2, 5, 'a'})
	require.Error(t, err)
}

func TestNewFollowsPlatformSupport(t *testing.T) {
	if supported {
		require.NotNil(t, New())
		return
	}
	require.Nil(t, New())
}

func TestLookupTXTDoesNotHideErrors(t *testing.T) {
	_, err := lookupTXT("this-name-should-not-resolve.invalid")
	require.Error(t, err)
}
