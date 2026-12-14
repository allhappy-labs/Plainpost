package autoconfig

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// The scripted DNS and HTTP world of Protocol/autoconfig-v1's detection.json:
// the Go vector reader runs Detect against it, and so does the core's
// DebugDetectProviderScripted hook (debugHooks only), through which the
// apps' Swift reader runs the same cases across the ABI. Nothing here
// touches the network.

// VectorSecond is what one abstract second of Protocol/autoconfig-v1 lasts;
// the budgets scale alike. Every reader uses it.
const VectorSecond = 150 * time.Millisecond

func scaledSeconds(seconds float64) time.Duration {
	return time.Duration(seconds * float64(VectorSecond))
}

type worldTiming struct {
	DelaySeconds float64 `json:"delaySeconds"`
	Hang         bool    `json:"hang"`
}

type mxAnswer struct {
	Records []struct {
		Preference uint16 `json:"preference"`
		Host       string `json:"host"`
	} `json:"records"`
	worldTiming
	Fail bool `json:"fail"`
}

type srvAnswer struct {
	Records []struct {
		Priority uint16 `json:"priority"`
		Weight   uint16 `json:"weight"`
		Port     uint16 `json:"port"`
		Target   string `json:"target"`
	} `json:"records"`
	worldTiming
	Fail bool `json:"fail"`
}

type httpAnswer struct {
	Status     int    `json:"status"`
	Body       string `json:"body"`
	PadBytes   int    `json:"padBytes"`
	RedirectTo string `json:"redirectTo"`
	worldTiming
}

// ScriptedCase is a detection.json case's input: the address, optional
// budgets (abstract seconds) and the world.
type ScriptedCase struct {
	Email   string `json:"email"`
	Budgets *struct {
		OverallSeconds float64 `json:"overallSeconds"`
		StageSeconds   float64 `json:"stageSeconds"`
	} `json:"budgets"`
	World struct {
		MX   map[string]mxAnswer   `json:"mx"`
		SRV  map[string]srvAnswer  `json:"srv"`
		HTTP map[string]httpAnswer `json:"http"`
	} `json:"world"`
}

// ScriptedResult is what DetectScripted saw: Detect's answer, and every DNS
// name and URL it asked for, each list sorted.
type ScriptedResult struct {
	Profile      Profile
	Found        bool
	DNSQueries   []string
	HTTPRequests []string
}

// DetectScripted runs Detect for one case against its world, with the
// budgets scaled by VectorSecond (8 s and 3 s unless the case sets them).
func DetectScripted(ctx context.Context, input ScriptedCase) (ScriptedResult, error) {
	world := &scriptedWorld{input: input}
	deps := Deps{DNS: world, HTTP: NewHTTPClient(world), OverallBudget: scaledSeconds(8), StageBudget: scaledSeconds(3)}
	if b := input.Budgets; b != nil {
		deps.OverallBudget, deps.StageBudget = scaledSeconds(b.OverallSeconds), scaledSeconds(b.StageSeconds)
	}
	profile, found, err := Detect(ctx, input.Email, deps)
	if err != nil {
		return ScriptedResult{}, err
	}
	world.mu.Lock()
	defer world.mu.Unlock()
	sorted := func(list []string) []string {
		out := append([]string{}, list...)
		sort.Strings(out)
		return out
	}
	return ScriptedResult{Profile: profile, Found: found, DNSQueries: sorted(world.dns), HTTPRequests: sorted(world.http)}, nil
}

// ParseScriptedCase decodes a detection.json input.
func ParseScriptedCase(raw []byte) (ScriptedCase, error) {
	var input ScriptedCase
	if err := json.Unmarshal(raw, &input); err != nil {
		return ScriptedCase{}, err
	}
	return input, nil
}

// wait sleeps as timing says; false when ctx ended first.
func wait(ctx context.Context, timing worldTiming) bool {
	if timing.Hang {
		<-ctx.Done()
		return false
	}
	if timing.DelaySeconds > 0 {
		select {
		case <-time.After(scaledSeconds(timing.DelaySeconds)):
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// scriptedWorld answers MX, SRV and HTTP from the case and logs every ask. A
// name or URL the world lacks answers nothing: no records, or HTTP 404.
type scriptedWorld struct {
	input ScriptedCase
	mu    sync.Mutex
	dns   []string
	http  []string
}

func (w *scriptedWorld) log(list *[]string, item string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	*list = append(*list, item)
}

func (w *scriptedWorld) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	w.log(&w.dns, name)
	answer := w.input.World.MX[name]
	if !wait(ctx, answer.worldTiming) {
		return nil, ctx.Err()
	}
	if answer.Fail {
		return nil, errors.New("scripted: lookup failed")
	}
	var records []*net.MX
	for _, r := range answer.Records {
		records = append(records, &net.MX{Host: r.Host, Pref: r.Preference})
	}
	return records, nil
}

func (w *scriptedWorld) LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error) {
	if service != "" || proto != "" {
		return "", nil, errors.New("scripted: service and proto must be empty")
	}
	w.log(&w.dns, name)
	answer := w.input.World.SRV[name]
	if !wait(ctx, answer.worldTiming) {
		return "", nil, ctx.Err()
	}
	if answer.Fail {
		return "", nil, errors.New("scripted: lookup failed")
	}
	var records []*net.SRV
	for _, r := range answer.Records {
		records = append(records, &net.SRV{Target: r.Target, Port: r.Port, Priority: r.Priority, Weight: r.Weight})
	}
	return name, records, nil
}

func (w *scriptedWorld) RoundTrip(request *http.Request) (*http.Response, error) {
	url := request.URL.String()
	w.log(&w.http, url)
	answer, ok := w.input.World.HTTP[url]
	if !ok {
		answer = httpAnswer{Status: http.StatusNotFound}
	}
	if !wait(request.Context(), answer.worldTiming) {
		return nil, request.Context().Err()
	}
	response := &http.Response{Request: request, Header: http.Header{}, ContentLength: -1}
	switch {
	case answer.RedirectTo != "":
		response.StatusCode = http.StatusFound
		response.Header.Set("Location", answer.RedirectTo)
		response.Body = io.NopCloser(strings.NewReader(""))
	default:
		response.StatusCode = answer.Status
		if response.StatusCode == 0 {
			response.StatusCode = http.StatusOK
		}
		response.Body = io.NopCloser(strings.NewReader(answer.Body + strings.Repeat(" ", answer.PadBytes)))
	}
	return response, nil
}
