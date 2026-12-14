package autoconfig

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strconv"
	"strings"

	"golang.org/x/text/encoding/htmlindex"
)

// Found is one supported IMAP × SMTP pair of an autoconfig file and the
// file's provider name (displayShortName, else displayName; may be empty).
type Found struct {
	Settings     Settings
	ProviderName string
}

// ParseConfig reads a Thunderbird autoconfig file (clientConfig version 1.1,
// the format of ISPDB and of a domain's own config-v1.1.xml) like
// MailAutoconfigXML.parse: every supported IMAP × SMTP pair in file order,
// IMAP servers in order, each with the SMTP servers in order. Servers on a
// plain socket or an unsupported port, non-IMAP incoming servers, unknown
// username placeholders and servers without password sign-in are skipped. A
// %EMAILDOMAIN% host is filled in from domain, or skipped when domain is
// empty. A file that doesn't parse yields nothing.
func ParseConfig(data []byte, domain string) []Found {
	reader, err := readConfig(data)
	if err != nil {
		return nil
	}
	var imap, smtp []serverEndpoint
	for _, server := range reader.incoming {
		if endpoint, ok := server.endpoint(domain, true); ok {
			imap = append(imap, endpoint)
		}
	}
	for _, server := range reader.outgoing {
		if endpoint, ok := server.endpoint(domain, false); ok {
			smtp = append(smtp, endpoint)
		}
	}
	name := reader.displayShortName
	if name == "" {
		name = reader.displayName
	}
	var pairs []Found
	for _, incoming := range imap {
		for _, outgoing := range smtp {
			if outgoing.username != "" && outgoing.username != incoming.username {
				continue
			}
			pairs = append(pairs, Found{
				Settings:     Settings{IMAP: incoming.endpoint, SMTP: outgoing.endpoint, Username: incoming.username},
				ProviderName: name,
			})
		}
	}
	return pairs
}

type configServer struct {
	kind, hostname, port, socketType string
	username                         *string
	authentications                  []string
}

type serverEndpoint struct {
	endpoint Endpoint
	username Username // empty: SMTP inherits IMAP's
}

func (s configServer) endpoint(domain string, imap bool) (serverEndpoint, bool) {
	want := "smtp"
	if imap {
		want = "imap"
	}
	if strings.ToLower(s.kind) != want {
		return serverEndpoint{}, false
	}
	var security Security
	switch strings.ToUpper(trim(s.socketType)) {
	case "SSL":
		security = SecuritySSL
	case "STARTTLS":
		security = SecuritySTARTTLS
	default:
		return serverEndpoint{}, false
	}
	port, err := strconv.Atoi(trim(s.port))
	if err != nil {
		return serverEndpoint{}, false
	}
	if len(s.authentications) > 0 {
		password := false
		for _, auth := range s.authentications {
			if a := strings.ToLower(trim(auth)); a == "password-cleartext" || a == "plain" {
				password = true
			}
		}
		if !password {
			return serverEndpoint{}, false
		}
	}
	host := strings.ToLower(trim(s.hostname))
	if strings.Contains(host, "%emaildomain%") {
		if domain == "" {
			return serverEndpoint{}, false
		}
		host = strings.ReplaceAll(host, "%emaildomain%", domain)
	}
	host, ok := discoveredHost(host)
	if !ok {
		return serverEndpoint{}, false
	}
	endpoint := Endpoint{Host: host, Port: port, Security: security}
	if imap && !endpoint.supportedIMAP() || !imap && !endpoint.supportedSMTP() {
		return serverEndpoint{}, false
	}
	var template Username
	if s.username != nil {
		switch trim(*s.username) {
		case "%EMAILADDRESS%":
			template = UsernameEmailAddress
		case "%EMAILLOCALPART%":
			template = UsernameLocalPart
		case "":
		default:
			return serverEndpoint{}, false
		}
	}
	// IMAP must say how to sign in; SMTP may inherit it.
	if imap && template == "" {
		return serverEndpoint{}, false
	}
	return serverEndpoint{endpoint: endpoint, username: template}, true
}

type configReader struct {
	displayName, displayShortName string
	incoming, outgoing            []configServer
}

// readConfig walks the document as XMLParser's delegate does in Swift (no
// namespace processing, no external entities): text is what was read since
// the last start or end tag. A document that isn't well-formed (unbalanced
// tags, no root, or content after the root) is an error.
func readConfig(data []byte) (configReader, error) {
	var reader configReader
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		encoding, err := htmlindex.Get(label)
		if err != nil {
			return nil, err
		}
		return encoding.NewDecoder().Reader(input), nil
	}
	var path []string
	var server *configServer
	var text strings.Builder
	rootClosed, sawRoot := false, false
	for {
		token, err := decoder.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return configReader{}, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			if rootClosed {
				return configReader{}, errors.New("content after the root element")
			}
			sawRoot = true
			name := qualified(t.Name)
			path = append(path, name)
			text.Reset()
			if name == "incomingServer" || name == "outgoingServer" {
				server = &configServer{}
				for _, attribute := range t.Attr {
					if attribute.Name.Space == "" && attribute.Name.Local == "type" {
						server.kind = attribute.Value
					}
				}
			}
		case xml.EndElement:
			name := qualified(t.Name)
			if len(path) == 0 || path[len(path)-1] != name {
				return configReader{}, errors.New("mismatched end tag")
			}
			parent := ""
			if len(path) >= 2 {
				parent = path[len(path)-2]
			}
			value := text.String()
			switch {
			case name == "incomingServer":
				if server != nil {
					reader.incoming = append(reader.incoming, *server)
				}
				server = nil
			case name == "outgoingServer":
				if server != nil {
					reader.outgoing = append(reader.outgoing, *server)
				}
				server = nil
			case name == "displayName" && parent == "emailProvider":
				if reader.displayName == "" {
					reader.displayName = trim(value)
				}
			case name == "displayShortName" && parent == "emailProvider":
				if reader.displayShortName == "" {
					reader.displayShortName = trim(value)
				}
			case name == "hostname" && server != nil:
				server.hostname = value
			case name == "port" && server != nil:
				server.port = value
			case name == "socketType" && server != nil:
				server.socketType = value
			case name == "username" && server != nil:
				server.username = &value
			case name == "authentication" && server != nil:
				server.authentications = append(server.authentications, value)
			}
			path = path[:len(path)-1]
			text.Reset()
			if len(path) == 0 {
				rootClosed = true
			}
		case xml.CharData:
			if len(path) == 0 {
				if len(bytes.TrimSpace(t)) > 0 {
					return configReader{}, errors.New("text outside the root element")
				}
				continue
			}
			text.Write(t)
		}
	}
	if !sawRoot || len(path) != 0 {
		return configReader{}, errors.New("unbalanced document")
	}
	return reader, nil
}

func qualified(name xml.Name) string {
	if name.Space != "" {
		return name.Space + ":" + name.Local
	}
	return name.Local
}
