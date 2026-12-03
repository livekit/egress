// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package source

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/protocol/livekit"
)

func consoleEvent(t *testing.T, args string) runtime.EventConsoleAPICalled {
	t.Helper()
	var ev runtime.EventConsoleAPICalled
	raw := `{"type":"log","executionContextId":1,"timestamp":1,"args":` + args + `}`
	require.NoError(t, jsonv2.Unmarshal(jsonv2.Value(raw), &ev))
	return ev
}

func stringArg(v string) string {
	return `{"type":"string","value":` + strconv.Quote(v) + `}`
}

func TestInboundStatsFields(t *testing.T) {
	stats := `{"trackSid":"TR_video","kind":"video","jitterBufferMs":612.5,"playoutClockMs":-12.5,"framesDecoded":300}`
	ev := consoleEvent(t, `[`+stringArg(inboundStatsLog)+`,`+stringArg(stats)+`]`)

	fields, ok := inboundStatsFields(ev.Args)
	require.True(t, ok)
	require.Equal(t, []any{
		"framesDecoded", float64(300),
		"jitterBufferMs", 612.5,
		"kind", "video",
		"playoutClockMs", -12.5,
		"trackSid", "TR_video",
	}, fields)

	for name, args := range map[string]string{
		"start recording": `[` + stringArg(startRecordingLog) + `]`,
		"other tag":       `[` + stringArg("SOMETHING_ELSE") + `,` + stringArg(stats) + `]`,
		"tag only":        `[` + stringArg(inboundStatsLog) + `]`,
		"malformed body":  `[` + stringArg(inboundStatsLog) + `,` + stringArg("{not json") + `]`,
		"object arg":      `[` + stringArg(inboundStatsLog) + `,{"type":"object","objectId":"1"}]`,
	} {
		_, ok := inboundStatsFields(consoleEvent(t, args).Args)
		require.False(t, ok, name)
	}
}

func TestInboundStatsSkipChromeLog(t *testing.T) {
	dir := t.TempDir()
	s := &WebSource{chromeLogger: newChromeLogger(dir)}

	stats := `{"trackSid":"TR_video","kind":"video"}`
	s.handleConsoleEvent(consoleEvent(t, `[`+stringArg(inboundStatsLog)+`,`+stringArg(stats)+`]`))
	s.handleConsoleEvent(consoleEvent(t, `[`+stringArg(startRecordingLog)+`]`))
	require.NoError(t, s.chromeLogger.Close())

	b, err := os.ReadFile(filepath.Join(dir, "chrome.log"))
	require.NoError(t, err)
	require.Contains(t, string(b), startRecordingLog)
	require.NotContains(t, string(b), inboundStatsLog)
	require.True(t, s.startRecording.IsBroken())
}

func TestChromeLoadsPlainHTTPPage(t *testing.T) {
	if !slices.ContainsFunc([]string{"google-chrome", "chromium", "chromium-browser"}, func(name string) bool {
		_, err := exec.LookPath(name)
		return err == nil
	}) {
		t.Skip("chrome not installed")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html><body>ok</body></html>"))
	}))
	t.Cleanup(srv.Close)

	// A public hostname on port 80 is subject to Chrome's HTTPS upgrades; the server only speaks HTTP.
	const host = "plain-http.example.com"
	p := &config.PipelineConfig{Info: &livekit.EgressInfo{EgressId: "EG_test"}}
	p.Width, p.Height = 640, 360
	p.ChromeFlags = map[string]any{
		"headless":            "new",
		"host-resolver-rules": fmt.Sprintf("MAP %s %s", host, srv.Listener.Addr()),
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), chromeOptions(p)...)
	t.Cleanup(allocCancel)
	chromeCtx, chromeCancel := chromedp.NewContext(allocCtx)
	t.Cleanup(chromeCancel)
	ctx, cancel := context.WithTimeout(chromeCtx, 30*time.Second)
	t.Cleanup(cancel)

	var status int64
	require.NoError(t, chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, tgt *chromedp.Target) error {
		r, err := chromedp.NavigateResponse("http://"+host+"/")(ctx, tgt)
		if err != nil {
			return err
		}
		status = r.Status
		return nil
	})))
	require.EqualValues(t, http.StatusOK, status)
}
