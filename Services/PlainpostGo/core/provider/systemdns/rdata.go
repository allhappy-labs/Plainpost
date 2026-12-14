package systemdns

import (
	"encoding/binary"
	"errors"
	"net"
	"sort"
	"strings"
)

var errMalformed = errors.New("systemdns: malformed record")

// The record types a Platform asks for.
const (
	TypeMX  = 15
	TypeSRV = 33
)

// MXRecords is the MX records in rdata (each one record's data, as DNS-SD
// hands it over), best preference first; one that doesn't parse is left out.
func MXRecords(rdata [][]byte) []*net.MX {
	out := records(rdata, parseMX)
	sortMX(out)
	return out
}

// SRVRecords is name, made absolute, and the SRV records in rdata, by priority
// and then weight; one that doesn't parse is left out.
func SRVRecords(name string, rdata [][]byte) (string, []*net.SRV) {
	out := records(rdata, parseSRV)
	sortSRV(out)
	if len(name) == 0 || name[len(name)-1] != '.' {
		name += "."
	}
	return name, out
}

// parseMX reads an MX record's data: a 16-bit preference and the exchange.
func parseMX(rdata []byte) (*net.MX, error) {
	if len(rdata) < 3 {
		return nil, errMalformed
	}
	host, err := parseName(rdata[2:])
	if err != nil {
		return nil, err
	}
	return &net.MX{Host: host, Pref: binary.BigEndian.Uint16(rdata)}, nil
}

// parseSRV reads an SRV record's data: priority, weight, port and the target.
func parseSRV(rdata []byte) (*net.SRV, error) {
	if len(rdata) < 7 {
		return nil, errMalformed
	}
	target, err := parseName(rdata[6:])
	if err != nil {
		return nil, err
	}
	return &net.SRV{
		Priority: binary.BigEndian.Uint16(rdata),
		Weight:   binary.BigEndian.Uint16(rdata[2:]),
		Port:     binary.BigEndian.Uint16(rdata[4:]),
		Target:   target,
	}, nil
}

// parseName reads an uncompressed wire-format name (DNS-SD hands record data
// over expanded) as net does: dotted, ending in ".". The root is ".".
func parseName(data []byte) (string, error) {
	var name strings.Builder
	for i := 0; ; {
		if i >= len(data) {
			return "", errMalformed
		}
		length := int(data[i])
		i++
		if length == 0 {
			break
		}
		// 0xC0 and up is a compression pointer, which expanded data never holds.
		if length > 63 || i+length > len(data) {
			return "", errMalformed
		}
		name.Write(data[i : i+length])
		name.WriteByte('.')
		i += length
	}
	if name.Len() == 0 {
		return ".", nil
	}
	if name.Len() > 254 {
		return "", errMalformed
	}
	return name.String(), nil
}

// records parses each record's data, skipping one that doesn't parse, as net
// keeps the valid records beside an invalid one.
func records[T any](rdata [][]byte, parse func([]byte) (*T, error)) []*T {
	var out []*T
	for _, data := range rdata {
		if record, err := parse(data); err == nil {
			out = append(out, record)
		}
	}
	return out
}

func sortMX(records []*net.MX) {
	sort.SliceStable(records, func(i, j int) bool { return records[i].Pref < records[j].Pref })
}

func sortSRV(records []*net.SRV) {
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].Priority != records[j].Priority {
			return records[i].Priority < records[j].Priority
		}
		return records[i].Weight > records[j].Weight
	})
}
