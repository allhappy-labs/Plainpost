package providertest

import (
	"bytes"
	"encoding/base64"
	"fmt"
	mrand "math/rand/v2"
	"strings"
	"time"
)

// The phase 0 spike's corpus (docs/research/2026-11-07-core-spike-results.md, "Fixture"): count messages in INBOX,
// 5-20 KB of text each (two in five also HTML), one in twenty with a 20-100 KB PDF, every seventh a reply to the one
// before, two in three unread. The device engine's 10k sync is measured against the spike's numbers on it.

// SpikeMailboxes are the generic mailboxes with count spike messages in INBOX, made on each read (Message.Source).
func SpikeMailboxes(count int) []Mailbox { return spikeMailboxes(false, count) }

// SpikeGmailMailboxes is SpikeMailboxes in Gmail's folders (DefaultMailboxes(true)), for a server with Options.Gmail.
func SpikeGmailMailboxes(count int) []Mailbox { return spikeMailboxes(true, count) }

func spikeMailboxes(gmail bool, count int) []Mailbox {
	boxes := DefaultMailboxes(gmail)
	for index := range boxes {
		if boxes[index].Name != "INBOX" {
			continue
		}
		for i := range count {
			var flags []string
			if i%3 == 0 {
				flags = []string{`\Seen`}
			}
			boxes[index].Messages = append(boxes[index].Messages, Message{Flags: flags, Source: func() []byte { return SpikeMessage(i) },
				InternalDate: spikeEpoch.Add(time.Duration(i) * 20 * time.Minute)})
		}
	}
	return boxes
}

var spikeEpoch = time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)

var words = strings.Fields(`the a meeting project invoice quarterly report update schedule review draft budget
proposal team customer release deadline agenda notes follow up call travel booking confirmation receipt order
shipping delivery account security newsletter offer discount event invitation dinner weekend family photos
holiday flight hotel contract signature approval feedback design roadmap sprint planning server database backup
incident latency capacity forecast hiring interview onboarding training workshop conference slides demo launch
marketing campaign analytics dashboard metrics revenue pricing support ticket bug fix patch deploy monitoring`)

var senders = []string{"Alice Martin", "Bob Chen", "Carla Rossi", "David Kim", "Eva Novak", "Farid Haddad",
	"Grace Lee", "Hugo Weber", "Ines Silva", "Jonas Berg", "Kira Ivanova", "Liam Walsh", "Mona Said",
	"Nils Holm", "Olga Petrenko", "Pablo Ruiz", "Quinn Ward", "Rosa Diaz", "Sam Patel", "Tara Singh"}

var domains = []string{"example.com", "news.example.org", "billing.example.net", "team.example.com"}

// SpikeMessage is message i: 5-20 KB of text (two in five also HTML), one in twenty with
// a 20-100 KB PDF attachment, every seventh a reply to the one before.
func SpikeMessage(i int) []byte {
	random := mrand.New(mrand.NewPCG(42, uint64(i)))
	pick := func(n int) string {
		parts := make([]string, n)
		for j := range parts {
			parts[j] = words[random.IntN(len(words))]
		}
		value := strings.Join(parts, " ")
		return strings.ToUpper(value[:1]) + value[1:]
	}
	sender := senders[random.IntN(len(senders))]
	from := strings.ToLower(strings.ReplaceAll(sender, " ", ".")) + "@" + domains[random.IntN(len(domains))]
	date := spikeEpoch.Add(time.Duration(i) * 20 * time.Minute)
	var text strings.Builder
	target := 5<<10 + random.IntN(15<<10)
	for text.Len() < target {
		text.WriteString(pick(8+random.IntN(20)) + ".\r\n")
		if random.IntN(4) == 0 {
			text.WriteString("\r\n")
		}
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Message-ID: <spike-%d@fixture.plainpost.test>\r\n", i)
	fmt.Fprintf(&out, "Date: %s\r\nFrom: %s <%s>\r\nTo: Spike <spike@example.test>\r\nSubject: %s\r\nMIME-Version: 1.0\r\n", date.Format(time.RFC1123Z), sender, from, pick(4+random.IntN(6)))
	if i > 0 && i%7 == 0 {
		fmt.Fprintf(&out, "In-Reply-To: <spike-%d@fixture.plainpost.test>\r\nReferences: <spike-%d@fixture.plainpost.test>\r\n", i-1, i-1)
	}
	html := random.IntN(5) < 2
	body := func() {
		if !html {
			out.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n" + text.String())
			return
		}
		out.WriteString("Content-Type: multipart/alternative; boundary=\"alt\"\r\n\r\n")
		out.WriteString("--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + text.String() + "\r\n")
		out.WriteString("--alt\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body><p>" + strings.ReplaceAll(text.String(), "\r\n", "</p><p>") + "</p></body></html>\r\n--alt--\r\n")
	}
	if random.IntN(20) != 0 {
		body()
		return out.Bytes()
	}
	out.WriteString("Content-Type: multipart/mixed; boundary=\"mixed\"\r\n\r\n--mixed\r\n")
	body()
	size := 20<<10 + random.IntN(80<<10)
	payload := make([]byte, size)
	for j := range payload {
		payload[j] = byte(random.Uint32())
	}
	encoded := base64.StdEncoding.EncodeToString(payload)
	name := strings.ReplaceAll(strings.ToLower(pick(2)), " ", "-") + ".pdf"
	fmt.Fprintf(&out, "\r\n--mixed\r\nContent-Type: application/pdf; name=\"%s\"\r\nContent-Disposition: attachment; filename=\"%s\"\r\nContent-Transfer-Encoding: base64\r\n\r\n", name, name)
	for len(encoded) > 76 {
		out.WriteString(encoded[:76] + "\r\n")
		encoded = encoded[76:]
	}
	out.WriteString(encoded + "\r\n--mixed--\r\n")
	return out.Bytes()
}
