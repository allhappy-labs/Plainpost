package providertest

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"strings"
	"time"
)

// Load mail: the generated mailboxes of a load fake's users (Options.PerUser
// with UserMailboxes). Every message is a pure function of the user name and
// its index, made again on each read (Message.Source), so thousands of users
// with hundreds of messages each cost only their metadata, and a restarted
// fake serves the same mail.
//
// Of count messages, index i goes to Sent when i%20 is 0 or 1, to Archive
// when it is 2, and to INBOX otherwise; an INBOX message is unread unless
// i%3 == 0, everything else is read. Bodies are 1-16 KB of text (two in
// five also as HTML); one message in eight carries a 20-400 KB attachment.

// loadEpoch anchors the seeded messages' dates (one every 30 minutes).
var loadEpoch = time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)

// LoadMailboxes are user's generic mailboxes (INBOX, Archive, Drafts, Junk,
// Sent, Trash) holding count generated messages.
func LoadMailboxes(user string, count int) []Mailbox {
	boxes := DefaultMailboxes(false)
	index := map[string]int{}
	for i, box := range boxes {
		index[box.Name] = i
	}
	for i := range count {
		name, unread := loadPlacement(i)
		flags := []string{`\Seen`}
		if unread {
			flags = nil
		}
		message := Message{Flags: flags, Source: loadSource(user, i), InternalDate: loadEpoch.Add(time.Duration(i) * 30 * time.Minute)}
		boxes[index[name]].Messages = append(boxes[index[name]].Messages, message)
	}
	return boxes
}

// LoadInbox is how many of count generated messages sit in INBOX and how
// many of those are unread.
func LoadInbox(count int) (messages, unread int) {
	for i := range count {
		if name, isUnread := loadPlacement(i); name == "INBOX" {
			messages++
			if isUnread {
				unread++
			}
		}
	}
	return messages, unread
}

func loadPlacement(i int) (mailbox string, unread bool) {
	switch i % 20 {
	case 0, 1:
		return "Sent", false
	case 2:
		return "Archive", false
	}
	return "INBOX", i%3 != 0
}

func loadSource(user string, i int) func() []byte {
	return func() []byte { return LoadMessage(user, i, "") }
}

var loadWords = strings.Fields(`the a meeting project invoice quarterly report update schedule
review draft budget proposal team customer release deadline agenda notes follow up call
travel booking confirmation receipt order shipping delivery account security password
newsletter offer discount event invitation dinner weekend family photos holiday flight
hotel contract signature approval feedback design roadmap sprint planning migration server
database backup incident postmortem latency throughput capacity forecast hiring interview
candidate offer onboarding training workshop conference talk slides demo prototype launch
marketing campaign analytics dashboard metrics revenue churn retention pricing plan tier
support ticket bug fix patch deploy rollback monitoring alert pager rotation weekly monthly
annual summary minutes action items decision owner timeline milestone risk dependency`)

var loadSenders = []string{"Alice Martin", "Bob Chen", "Carla Rossi", "David Kim", "Eva Novak", "Farid Haddad",
	"Grace Lee", "Hugo Weber", "Ines Silva", "Jonas Berg", "Kira Ivanova", "Liam Walsh", "Mona Said", "Nils Holm",
	"Olga Petrenko", "Pablo Ruiz", "Quinn Ward", "Rosa Diaz", "Sam Patel", "Tara Singh"}

// LoadMessage is the index-th generated message of user. A non-empty
// subject replaces the generated one (an injected message carries its
// marker there); its Date is then now.
func LoadMessage(user string, index int, subject string) []byte {
	seed := fnv.New64a()
	_, _ = seed.Write([]byte(user))
	random := rand.New(rand.NewPCG(seed.Sum64(), uint64(index)))
	words := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = loadWords[random.IntN(len(loadWords))]
		}
		return strings.Join(parts, " ")
	}
	sentence := func(n int) string {
		value := words(n)
		return strings.ToUpper(value[:1]) + value[1:]
	}
	sender := loadSenders[random.IntN(len(loadSenders))]
	from := strings.ToLower(strings.ReplaceAll(sender, " ", ".")) + "@example.com"
	date := loadEpoch.Add(time.Duration(index) * 30 * time.Minute)
	if subject == "" {
		subject = sentence(4 + random.IntN(6))
	} else {
		date = time.Now().UTC()
	}
	var text strings.Builder
	for text.Len() < 1024+random.IntN(15*1024) {
		text.WriteString(sentence(8+random.IntN(20)) + ".\r\n")
		if random.IntN(4) == 0 {
			text.WriteString("\r\n")
		}
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Message-ID: <load-%d-%x@load.plainpost.test>\r\n", index, seed.Sum64())
	fmt.Fprintf(&out, "Date: %s\r\nFrom: %s <%s>\r\nTo: <%s>\r\nSubject: %s\r\nMIME-Version: 1.0\r\n", date.Format(time.RFC1123Z), sender, from, user, subject)
	if index > 0 && index%7 == 0 {
		fmt.Fprintf(&out, "In-Reply-To: <load-%d-%x@load.plainpost.test>\r\n", index-1, seed.Sum64())
	}
	html := random.IntN(5) < 2
	attachment := random.IntN(8) == 0
	body := func() {
		if !html {
			out.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n" + text.String())
			return
		}
		out.WriteString("Content-Type: multipart/alternative; boundary=\"alt\"\r\n\r\n")
		out.WriteString("--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + text.String() + "\r\n")
		out.WriteString("--alt\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body><p>" + strings.ReplaceAll(text.String(), "\r\n", "</p><p>") + "</p></body></html>\r\n--alt--\r\n")
	}
	if !attachment {
		body()
		return out.Bytes()
	}
	out.WriteString("Content-Type: multipart/mixed; boundary=\"mixed\"\r\n\r\n--mixed\r\n")
	body()
	size := 20<<10 + random.IntN(380<<10)
	payload := make([]byte, size)
	for i := 0; i+8 <= size; i += 8 {
		value := random.Uint64()
		for j := range 8 {
			payload[i+j] = byte(value >> (8 * j))
		}
	}
	encoded := base64.StdEncoding.EncodeToString(payload)
	name := strings.ReplaceAll(words(2), " ", "-") + ".pdf"
	fmt.Fprintf(&out, "\r\n--mixed\r\nContent-Type: application/pdf; name=\"%s\"\r\nContent-Disposition: attachment; filename=\"%s\"\r\nContent-Transfer-Encoding: base64\r\n\r\n", name, name)
	for len(encoded) > 76 {
		out.WriteString(encoded[:76] + "\r\n")
		encoded = encoded[76:]
	}
	out.WriteString(encoded + "\r\n--mixed--\r\n")
	return out.Bytes()
}
