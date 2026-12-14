package provider

import (
	"strconv"
	"strings"
)

// copyUID is a COPYUID response code (RFC 4315 §3): the destination's UIDVALIDITY and each
// source UID beside the UID its copy got there. The zero value names nothing.
type copyUID struct {
	validity    uint32
	source      []uint32
	destination []uint32
}

// parseCopyUID finds the COPYUID code among a command's untagged lines (`* OK [COPYUID v src dst]`).
// A missing or malformed one, or sets of different lengths, give the zero value.
func parseCopyUID(lines []string) copyUID {
	for _, line := range lines {
		start := indexASCIIFold(line, "[COPYUID ")
		if start < 0 {
			continue
		}
		rest := line[start+len("[COPYUID "):]
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return copyUID{}
		}
		fields := strings.Fields(rest[:end])
		if len(fields) != 3 {
			return copyUID{}
		}
		validity, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil || validity == 0 {
			return copyUID{}
		}
		source, okSource := expandUIDSet(fields[1])
		destination, okDestination := expandUIDSet(fields[2])
		if !okSource || !okDestination || len(source) != len(destination) {
			return copyUID{}
		}
		return copyUID{validity: uint32(validity), source: source, destination: destination}
	}
	return copyUID{}
}

// destinationOf is rawID's UID in the destination, as a raw ID; empty unless the code names rawID and its
// UIDVALIDITY is the one the move bound (expected; 0 binds none).
func (c copyUID) destinationOf(rawID string, expected uint32) string {
	if c.validity == 0 || (expected != 0 && c.validity != expected) {
		return ""
	}
	uid, err := strconv.ParseUint(rawID, 10, 32)
	if err != nil {
		return ""
	}
	for index, source := range c.source {
		if source == uint32(uid) {
			return strconv.FormatUint(uint64(c.destination[index]), 10)
		}
	}
	return ""
}

// maxCopyUIDs bounds one expanded COPYUID set: a move sends at most a batch of UIDs.
const maxCopyUIDs = 1 << 16

// expandUIDSet expands a uid-set ("4", "4:6", "4,9:10") in its written order; a range runs low to high
// whichever way it is written (RFC 3501 seq-range). Wildcards and zero are refused.
func expandUIDSet(set string) ([]uint32, bool) {
	var out []uint32
	for _, part := range strings.Split(set, ",") {
		low, high, isRange := strings.Cut(part, ":")
		first, err := strconv.ParseUint(low, 10, 32)
		if err != nil || first == 0 {
			return nil, false
		}
		last := first
		if isRange {
			if last, err = strconv.ParseUint(high, 10, 32); err != nil || last == 0 {
				return nil, false
			}
		}
		if first > last {
			first, last = last, first
		}
		if uint64(len(out))+last-first+1 > maxCopyUIDs {
			return nil, false
		}
		for uid := first; uid <= last; uid++ {
			out = append(out, uint32(uid))
		}
	}
	return out, len(out) > 0
}
