//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The Go side of the client-runtime design's §7.1 items 8 and 9 (#32): what opening a conversation and handing an
// attachment over cost at the bridge, without Swift. docs/plans/2026-11-21-core-api-cursors-design.md.

// timedCall is one Call's reply and its time.
func timedCall(t *testing.T, handle int64, request map[string]any) ([]byte, time.Duration) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"request": request})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	reply := Call(handle, data)
	elapsed := time.Since(started)
	if response := decodeResponse(t, reply); !response.Ok {
		t.Fatalf("%v: %+v", request["kind"], response.Error)
	}
	return reply, elapsed
}

// seedOpenFixture seeds ConversationOpenTests.testMeasureConversationOpen's conversation of n messages: a 2 KiB plain
// and a 6 KiB HTML body each, a 120 KiB HTML body on every fifth instead, a 200 KB attachment on every fourth.
func seedOpenFixture(t *testing.T, handle int64, n int) {
	t.Helper()
	messages := make([]map[string]any, n)
	for i := range messages {
		html := strings.Repeat("<p>hello</p>", 6*1024/12)
		if i%5 == 4 {
			html = strings.Repeat("<p>hello</p>", 120*1024/12)
		}
		attachments := []map[string]any{}
		if i%4 == 3 {
			attachments = append(attachments, map[string]any{"partPath": "2", "filename": "a.bin", "mimeType": "application/octet-stream",
				"byteCount": 200_000, "sha256": strings.Repeat("0", 64)})
		}
		messages[i] = map[string]any{"id": fmt.Sprintf("open-%03d", i), "threadID": "thr-open", "sentAt": 1_795_000_000 + i*60,
			"body": strings.Repeat("plain text ", 2*1024/11), "bodyHTML": html, "attachments": attachments}
	}
	if _, elapsed := timedCall(t, handle, map[string]any{"kind": "DebugSeedConversation", "messages": messages, "drafts": []any{}}); elapsed < 0 {
		t.Fatal("unreachable")
	}
}

// TestConversationOpenCost logs, for conversations of 1, 20 and 50 messages, the 3 + 3N reads the reader made before
// C2 against ConversationOpen plus one MessageBody per large body (the reader reads every ref at open): calls, reply
// bytes, file bytes and the median time of 11 opens after a warm-up.
func TestConversationOpenCost(t *testing.T) {
	if raceEnabled || testing.Short() {
		t.Skip("timing is meaningless under -race: go test -tags \"libsqlite3 sqlite_omit_load_extension\" -run TestConversationOpenCost -v ./core/ffi")
	}
	all := map[string]any{"all": true, "ids": []string{}}
	for _, n := range []int{1, 20, 50} {
		handle, _ := openCore(t, map[string]any{"debugHooks": true}, Host{})
		seedOpenFixture(t, handle, n)
		opened := fmt.Sprintf("open-%03d", n-1)
		before := func() (calls, bytes, files int) {
			reply, _ := timedCall(t, handle, map[string]any{"kind": "ThreadDetail", "messageID": opened, "scope": all})
			var detail struct {
				Result struct {
					Messages []struct {
						ID string `json:"id"`
					} `json:"messages"`
				} `json:"result"`
			}
			if err := json.Unmarshal(reply, &detail); err != nil {
				t.Fatal(err)
			}
			calls, bytes = 1, len(reply)
			for _, r := range []map[string]any{{"kind": "MessageAccount", "messageID": opened}, {"kind": "ReadThread", "threadID": "thr-open"}} {
				reply, _ := timedCall(t, handle, r)
				calls, bytes = calls+1, bytes+len(reply)
			}
			for _, m := range detail.Result.Messages {
				for _, r := range []map[string]any{{"kind": "MessageAccount", "messageID": m.ID}, {"kind": "MailSources"},
					{"kind": "MessageAttachments", "messageID": m.ID}} {
					reply, _ := timedCall(t, handle, r)
					calls, bytes = calls+1, bytes+len(reply)
				}
			}
			return calls, bytes, 0
		}
		after := func() (calls, bytes, files int) {
			reply, _ := timedCall(t, handle, map[string]any{"kind": "ConversationOpen", "messageID": opened, "scope": all})
			var open struct {
				Result struct {
					Messages []struct {
						Message struct {
							ID string `json:"id"`
						} `json:"message"`
						BodyRefs []string `json:"bodyRefs"`
					} `json:"messages"`
				} `json:"result"`
			}
			if err := json.Unmarshal(reply, &open); err != nil {
				t.Fatal(err)
			}
			calls, bytes = 1, len(reply)
			for _, m := range open.Result.Messages {
				for _, part := range m.BodyRefs {
					reply, _ := timedCall(t, handle, map[string]any{"kind": "MessageBody", "messageID": m.Message.ID, "part": part})
					calls, bytes = calls+1, bytes+len(reply)
					var body struct {
						Result struct {
							Bytes struct {
								Path      *string `json:"path"`
								ByteCount int     `json:"byteCount"`
							} `json:"bytes"`
						} `json:"result"`
					}
					if err := json.Unmarshal(reply, &body); err != nil {
						t.Fatal(err)
					}
					if p := body.Result.Bytes.Path; p != nil {
						data, err := os.ReadFile(*p)
						if err != nil {
							t.Fatal(err)
						}
						files += len(data)
						_ = os.Remove(*p) // the host owns a handed-over file
					}
				}
			}
			return calls, bytes, files
		}
		for _, way := range []struct {
			name string
			open func() (int, int, int)
		}{{"3 + 3N reads", before}, {"ConversationOpen", after}} {
			way.open() // warm-up
			times := make([]time.Duration, 11)
			var calls, bytes, files int
			for i := range times {
				started := time.Now()
				calls, bytes, files = way.open()
				times[i] = time.Since(started)
			}
			slices.Sort(times)
			t.Logf("%2d messages, %-16s %6.2f ms median, %3d calls, %8d reply bytes, %8d file bytes",
				n, way.name, float64(times[5].Microseconds())/1000, calls, bytes, files)
		}
	}
}

// peakRSS resets the process's peak resident set (Linux clear_refs 5) when reset, and answers it in bytes; -1 where
// /proc doesn't say.
func peakRSS(reset bool) int64 {
	if reset {
		if err := os.WriteFile("/proc/self/clear_refs", []byte("5"), 0); err != nil {
			return -1
		}
	}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
			if err == nil {
				return kb * 1024
			}
		}
	}
	return -1
}

// TestAttachmentHandOffCost logs opening a 10 MiB and a 50 MiB attachment (§7.1 item 9): AttachmentBytes with the
// host's destination (C2) against the 512 KiB chunk loop the apps ran before, each with its time and the process's
// peak resident set above the start (SQLite loads a blob whole for substr, so the loop paid that per chunk).
func TestAttachmentHandOffCost(t *testing.T) {
	if raceEnabled || testing.Short() {
		t.Skip("timing is meaningless under -race: go test -tags \"libsqlite3 sqlite_omit_load_extension\" -run TestAttachmentHandOffCost -v ./core/ffi")
	}
	for _, size := range []int{10 << 20, 50 << 20} {
		handle, dir := openCore(t, map[string]any{"debugHooks": true}, Host{})
		timedCall(t, handle, map[string]any{"kind": "DebugSeedConversation", "drafts": []any{}, "messages": []map[string]any{{
			"id": "big", "threadID": "thr-big", "body": "see attached", "attachments": []map[string]any{{"partPath": "2",
				"filename": "big.bin", "mimeType": "application/octet-stream", "byteCount": size, "sha256": strings.Repeat("0", 64)}}}}})
		destination := filepath.Join(dir, "host", "big.bin")
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			t.Fatal(err)
		}
		toDestination := func() {
			timedCall(t, handle, map[string]any{"kind": "AttachmentBytes", "messageID": "big", "partPath": "2", "offset": 0,
				"length": size, "destination": destination})
		}
		chunkLoop := func() {
			const chunk = 512 << 10
			out, err := os.Create(destination + ".loop")
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			for offset := 0; offset < size; offset += chunk {
				reply, _ := timedCall(t, handle, map[string]any{"kind": "AttachmentBytes", "messageID": "big", "partPath": "2",
					"offset": offset, "length": min(chunk, size-offset)})
				var r struct {
					Result struct {
						Bytes struct {
							Inline *string `json:"inlineBase64"`
							Path   *string `json:"path"`
						} `json:"bytes"`
					} `json:"result"`
				}
				if err := json.Unmarshal(reply, &r); err != nil {
					t.Fatal(err)
				}
				if p := r.Result.Bytes.Path; p != nil {
					data, err := os.ReadFile(*p)
					if err != nil {
						t.Fatal(err)
					}
					_, _ = out.Write(data)
					_ = os.Remove(*p)
				}
			}
		}
		for _, way := range []struct {
			name string
			run  func()
		}{{"destination", toDestination}, {"512 KiB chunk loop", chunkLoop}} {
			way.run() // warm-up
			start := peakRSS(true)
			times := make([]time.Duration, 3)
			for i := range times {
				started := time.Now()
				way.run()
				times[i] = time.Since(started)
			}
			slices.Sort(times)
			peak := peakRSS(false)
			t.Logf("%2d MiB %-18s %8.1f ms median of 3, peak RSS +%d MiB (from %d MiB)",
				size>>20, way.name, float64(times[1].Microseconds())/1000, (peak-start)>>20, start>>20)
		}
		if info, err := os.Stat(destination); err != nil || info.Size() != int64(size) {
			t.Fatalf("destination: %v, %v", info, err)
		}
	}
}
