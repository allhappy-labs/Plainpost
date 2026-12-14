package wire

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// FetchResponse is one untagged response of a multi-message UID FETCH. Each
// literal is cut out of Line and replaced by the atom LiteralPlaceholder(i),
// with its bytes in Literals[i]; a literal longer than the caller's per-literal
// bound is read past and left nil, so one oversized message never costs the
// rest of the batch its connection.
type FetchResponse struct {
	Line     string
	Literals [][]byte
}

// LiteralPlaceholder is the atom that stands for Literals[index] in Line.
func LiteralPlaceholder(index int) string { return "{#" + strconv.Itoa(index) + "}" }

// FetchResponses runs one command (a UID FETCH over many messages) and returns
// every untagged response up to its tagged OK. A server answers such a FETCH
// in one round trip; a provider that takes a second or more per command (as
// Gmail does) would otherwise cost that per message and per body part.
//
// Every physical line keeps the ordinary line bound, and maximumTotal bounds
// all bytes read, including literals that are read past. Any error leaves the
// stream position unknown except a tagged NO or BAD, so the caller must not
// reuse the connection after one.
func (c *Client) FetchResponses(ctx context.Context, command string, maximumLiteral, maximumTotal int64) ([]FetchResponse, error) {
	if c == nil || maximumLiteral < 0 || maximumTotal <= 0 || command == "" || strings.ContainsAny(command, "\r\n\x00") {
		return nil, ErrProtocol
	}
	fetchCtx, cancel := c.bounded(ctx, fetchLimit)
	defer cancel()
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	if err := c.write(fetchCtx, tag+" "+command+"\r\n"); err != nil {
		return nil, err
	}
	var responses []FetchResponse
	var total int64
	lines := 0
	next := func() (string, error) {
		line, err := c.readLine(fetchCtx)
		if err != nil {
			return "", err
		}
		lines++
		total += int64(len(line)) + 2
		if lines > maxResponseLines || total > maximumTotal {
			return "", ErrResourceLimit
		}
		return line, nil
	}
	for {
		line, err := next()
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(line, tag+" OK") {
			return responses, nil
		}
		if strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD") {
			return nil, taggedFailure(line)
		}
		var response FetchResponse
		var assembled strings.Builder
		for {
			length, marker, ok := literalMarker(line)
			if !ok {
				assembled.WriteString(line)
				break
			}
			if length > maximumTotal-total {
				return nil, ErrResourceLimit
			}
			assembled.WriteString(line[:marker])
			assembled.WriteString(LiteralPlaceholder(len(response.Literals)))
			if err := c.deadline(fetchCtx); err != nil {
				return nil, err
			}
			if length > maximumLiteral {
				if _, err := io.CopyN(io.Discard, c.r, length); err != nil {
					return nil, ErrUnavailable
				}
				response.Literals = append(response.Literals, nil)
			} else {
				payload := make([]byte, length)
				if _, err := io.ReadFull(c.r, payload); err != nil {
					return nil, ErrUnavailable
				}
				response.Literals = append(response.Literals, payload)
			}
			total += length
			if line, err = next(); err != nil {
				return nil, err
			}
		}
		response.Line = assembled.String()
		responses = append(responses, response)
	}
}

// UIDSet renders distinct UIDs as an IMAP sequence set, with runs of
// consecutive UIDs as ranges ("3:7,9,12:13"), so a page of a hundred UIDs is
// a short command. It never names a UID that is not in uids.
func UIDSet(uids []uint32) string {
	sorted := append([]uint32(nil), uids...)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left] < sorted[right] })
	var set strings.Builder
	for index := 0; index < len(sorted); {
		start := sorted[index]
		end := start
		index++
		for index < len(sorted) && (sorted[index] == end || sorted[index] == end+1) {
			end = sorted[index]
			index++
		}
		if set.Len() > 0 {
			set.WriteByte(',')
		}
		set.WriteString(strconv.FormatUint(uint64(start), 10))
		if end != start {
			set.WriteByte(':')
			set.WriteString(strconv.FormatUint(uint64(end), 10))
		}
	}
	return set.String()
}
