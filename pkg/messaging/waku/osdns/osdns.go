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
		answer []byte
		err    error
	}
	done := make(chan result, 1)
	go func() {
		defer panics.LogOnPanic()
		answer, err := queryTXT(domain)
		done <- result{answer, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-done:
		if res.err != nil {
			return nil, res.err
		}
		return parseTXT(res.answer)
	}
}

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
