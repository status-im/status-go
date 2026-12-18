// Package osdns resolves DNS TXT records through the operating system's resolver.
//
// Go reads /etc/resolv.conf for TXT lookups, which mobile app sandboxes do not
// have, so on Android and iOS the query is handed to the OS instead.
package osdns

import (
	"context"
	"errors"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/status-im/status-go/internal/panics"
)

const maxAnswerSize = 8192

// Resolver looks up TXT records through the OS resolver.
type Resolver struct{}

// New returns the OS resolver, or nil where Go's own resolver works.
func New() *Resolver {
	if !supported {
		return nil
	}
	return &Resolver{}
}

// LookupTXT returns the TXT records of domain, each record's strings joined.
func (r *Resolver) LookupTXT(ctx context.Context, domain string) ([]string, error) {
	type result struct {
		records []string
		err     error
	}
	done := make(chan result, 1)
	go func() {
		defer panics.LogOnPanic()
		records, err := lookupTXT(domain)
		done <- result{records, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-done:
		return res.records, res.err
	}
}

// parseTXT reads the TXT records from a DNS response message.
func parseTXT(answer []byte) ([]string, error) {
	var p dnsmessage.Parser
	header, err := p.Start(answer)
	if err != nil {
		return nil, err
	}
	if header.RCode != dnsmessage.RCodeSuccess {
		return nil, errors.New("dns lookup failed: " + header.RCode.String())
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil, err
	}
	var records []string
	for {
		h, err := p.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			return records, nil
		}
		if err != nil {
			return nil, err
		}
		if h.Type != dnsmessage.TypeTXT {
			if err := p.SkipAnswer(); err != nil {
				return nil, err
			}
			continue
		}
		txt, err := p.TXTResource()
		if err != nil {
			return nil, err
		}
		record := ""
		for _, s := range txt.TXT {
			record += s
		}
		records = append(records, record)
	}
}

// joinTXTData joins the length-prefixed strings of one TXT record's RDATA.
func joinTXTData(rdata []byte) (string, error) {
	record := make([]byte, 0, len(rdata))
	for len(rdata) > 0 {
		n := int(rdata[0])
		if 1+n > len(rdata) {
			return "", errors.New("malformed TXT record")
		}
		record = append(record, rdata[1:1+n]...)
		rdata = rdata[1+n:]
	}
	return string(record), nil
}

// splitTXTRecords reads TXT RDATA entries, each prefixed with a 2-byte big-endian length.
func splitTXTRecords(buf []byte) ([]string, error) {
	var records []string
	for len(buf) > 0 {
		if len(buf) < 2 {
			return nil, errors.New("malformed TXT record list")
		}
		n := int(buf[0])<<8 | int(buf[1])
		if 2+n > len(buf) {
			return nil, errors.New("malformed TXT record list")
		}
		record, err := joinTXTData(buf[2 : 2+n])
		if err != nil {
			return nil, err
		}
		records = append(records, record)
		buf = buf[2+n:]
	}
	return records, nil
}
