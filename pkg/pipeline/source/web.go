// Copyright 2023 LiveKit, Inc.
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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/inspector"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/frostbyte73/core"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/pipeline/source/pulse"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/logger/medialogutils"
)

const (
	startRecordingLog = "START_RECORDING"
	endRecordingLog   = "END_RECORDING"
	inboundStatsLog   = "INBOUND_RTP_STATS"

	chromeFailedToStart       = "chrome failed to start:"
	chromeCertVerifierChanged = "net::ERR_CERT_VERIFIER_CHANGED"
	chromeConnectionClosed    = "net::ERR_CONNECTION_CLOSED"

	chromeTimeout = time.Second * 30
	chromeRetries = 3
	// chrome and Xvfb are started in the same millisecond, so back-to-back
	// attempts would all land before a slow display is listening
	chromeRetryDelay = time.Millisecond * 500
)

type WebSource struct {
	pulseSink    string
	xvfb         *exec.Cmd
	closeChrome  context.CancelFunc
	chromeLogger *lumberjack.Logger

	startRecording       core.Fuse
	startRecordingLogged atomic.Bool
	endRecording         core.Fuse
	closed               core.Fuse

	info *livekit.EgressInfo
}

func NewWebSource(ctx context.Context, p *config.PipelineConfig) (*WebSource, error) {
	ctx, span := tracer.Start(ctx, "WebInput.New")
	defer span.End()

	p.Display = fmt.Sprintf(":%d", 10+rand.Intn(2147483637))

	s := &WebSource{
		info: p.Info,
	}
	if !p.AwaitStartSignal {
		s.startRecording.Break()
	}

	if err := s.createPulseSink(ctx, p); err != nil {
		logger.Errorw("failed to create pulse sink", err)
		s.Close()
		return nil, err
	}

	if err := s.launchXvfb(ctx, p); err != nil {
		logger.Errorw("failed to launch xvfb", err, "display", p.Display)
		s.Close()
		return nil, err
	}

	if err := s.launchChrome(ctx, p); err != nil {
		logger.Warnw("failed to launch chrome", err)
		s.Close()
		return nil, err
	}

	return s, nil
}

func (s *WebSource) StartRecording() <-chan struct{} {
	return s.startRecording.Watch()
}

func (s *WebSource) EndRecording() <-chan struct{} {
	return s.endRecording.Watch()
}

func (s *WebSource) GetStartedAt() int64 {
	return time.Now().UnixNano()
}

func (s *WebSource) GetEndedAt() int64 {
	return time.Now().UnixNano()
}

func (s *WebSource) Close() {
	s.closed.Once(func() {
		if s.closeChrome != nil {
			logger.Debugw("closing chrome")
			s.closeChrome()
		}

		if s.xvfb != nil {
			logger.Debugw("closing X display")
			_ = s.xvfb.Process.Kill()
			_ = s.xvfb.Wait()
		}

		if s.pulseSink != "" {
			logger.Debugw("unloading pulse module")
			if err := exec.Command("pactl", "unload-module", s.pulseSink).Run(); err != nil {
				logger.Errorw("failed to unload pulse sink", err)
			}
		}
		if s.chromeLogger != nil {
			_ = s.chromeLogger.Close()
			s.chromeLogger = nil
		}
	})
}

// creates a new pulse audio sink
func (s *WebSource) createPulseSink(ctx context.Context, p *config.PipelineConfig) error {
	_, span := tracer.Start(ctx, "WebInput.createPulseSink")
	defer span.End()

	logger.Debugw("creating pulse sink")
	cmd := exec.Command("pactl",
		"load-module", "module-null-sink",
		fmt.Sprintf("sink_name=\"%s\"", p.Info.EgressId),
		fmt.Sprintf("sink_properties=device.description=\"%s\"", p.Info.EgressId),
		fmt.Sprintf("rate=%d", pulse.SinkSampleRate),
		// otherwise the sink fills 2s ahead before chrome connects, and chrome's playback stalls until that time has passed
		"norewinds=1",
	)
	var b bytes.Buffer
	l := medialogutils.NewCmdLogger(func(s string) {
		logger.Infow(fmt.Sprintf("pactl: %s", s))
	})
	cmd.Stdout = &b
	cmd.Stderr = l
	err := cmd.Run()
	if err != nil {
		if out := b.Bytes(); out != nil {
			_, _ = l.Write(out)
		}
		return errors.ErrProcessFailed("pulse", err)
	}

	s.pulseSink = strings.TrimRight(b.String(), "\n")
	return nil
}

// creates a new xvfb display
func (s *WebSource) launchXvfb(ctx context.Context, p *config.PipelineConfig) error {
	_, span := tracer.Start(ctx, "WebInput.launchXvfb")
	defer span.End()

	// chrome shrinks its window by a pixel when it would exactly fill the screen, so give it a
	// pixel of slack - the ximagesrc crops it back out
	dims := fmt.Sprintf("%dx%dx%d", p.Width+1, p.Height+1, p.Depth)
	logger.Debugw("creating X display", "display", p.Display, "dims", dims)
	xvfb := exec.Command("Xvfb", p.Display, "-screen", "0", dims, "-ac", "-nolisten", "tcp", "-nolisten", "unix")
	if err := xvfb.Start(); err != nil {
		return errors.ErrProcessFailed("xvfb", err)
	}

	s.xvfb = xvfb
	return nil
}

func newChromeLogger(tmpDir string) *lumberjack.Logger {
	writer := &lumberjack.Logger{
		Filename:   filepath.Join(tmpDir, "chrome.log"),
		MaxSize:    100, // MB per file (smallest unit)
		MaxBackups: 1,   // current + 1 backup = 2 files total
		MaxAge:     7,   // days
		Compress:   false,
	}
	return writer
}

// chromedpErrorf logs node events chromedp does not track at debug, since egress never reads its DOM mirror.
func chromedpErrorf(format string, args ...any) {
	msg := fmt.Sprintf("chromedp: "+format, args...)
	switch {
	case strings.HasPrefix(format, "unhandled node event"):
		logger.Debugw(msg)
	case strings.HasPrefix(format, "unhandled page event"):
		logger.Warnw(msg, nil)
	default:
		logger.Errorw(msg, nil)
	}
}

// insecureChromeFlags returns the chrome flags controlled by the `insecure` config entry
func insecureChromeFlags(insecure bool) map[string]interface{} {
	return map[string]interface{}{
		"disable-web-security":           insecure,
		"allow-running-insecure-content": insecure,
		"ignore-certificate-errors":      insecure,
	}
}

// launches chrome and navigates to the url
func (s *WebSource) launchChrome(ctx context.Context, p *config.PipelineConfig) error {
	_, span := tracer.Start(ctx, "WebInput.launchChrome")
	defer span.End()

	webUrl := p.WebUrl
	if webUrl == "" {
		// build input url
		inputUrl, err := url.Parse(p.BaseUrl)
		if err != nil {
			return err
		}
		values := inputUrl.Query()
		values.Set("layout", p.Layout)
		values.Set("url", p.WsUrl)
		values.Set("token", p.Token)
		inputUrl.RawQuery = values.Encode()
		webUrl = inputUrl.String()
	}

	if p.Debug.EnableChromeLogging {
		s.chromeLogger = newChromeLogger(os.TempDir())
	}

	logger.Debugw("launching chrome", "url", webUrl, "sandbox", p.EnableChromeSandbox, "insecure", p.Insecure)

	opts := []chromedp.ExecAllocatorOption{
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
		chromedp.DisableGPU,

		// puppeteer default behavior
		chromedp.Flag("disable-infobars", true),
		chromedp.Flag("excludeSwitches", "enable-automation"),
		chromedp.Flag("disable-background-networking", true),
		chromedp.Flag("enable-features", "NetworkService,NetworkServiceInProcess"),
		chromedp.Flag("disable-background-timer-throttling", true),
		chromedp.Flag("disable-backgrounding-occluded-windows", true),
		chromedp.Flag("disable-breakpad", true),
		chromedp.Flag("disable-client-side-phishing-detection", true),
		chromedp.Flag("disable-default-apps", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.Flag("disable-features", "AudioServiceOutOfProcess,site-per-process,Translate,TranslateUI,BlinkGenPropertyTrees,HttpsFirstBalancedModeAutoEnable"),
		chromedp.Flag("disable-hang-monitor", true),
		chromedp.Flag("disable-ipc-flooding-protection", true),
		chromedp.Flag("disable-popup-blocking", true),
		chromedp.Flag("disable-prompt-on-repost", true),
		chromedp.Flag("disable-renderer-backgrounding", true),
		chromedp.Flag("disable-sync", true),
		chromedp.Flag("force-color-profile", "srgb"),
		chromedp.Flag("metrics-recording-only", true),
		chromedp.Flag("safebrowsing-disable-auto-update", true),
		chromedp.Flag("password-store", "basic"),
		chromedp.Flag("use-mock-keychain", true),

		// custom args
		chromedp.Flag("kiosk", true),
		chromedp.Flag("disable-translate", true),
		chromedp.Flag("enable-automation", false),
		chromedp.Flag("autoplay-policy", "no-user-gesture-required"),
		chromedp.Flag("window-position", "0,0"),

		// config
		chromedp.Flag("window-size", fmt.Sprintf("%d,%d", p.Width, p.Height)),
		chromedp.Flag("no-sandbox", !p.EnableChromeSandbox),

		// output
		chromedp.Env(fmt.Sprintf("PULSE_SINK=%s", p.Info.EgressId)),
		chromedp.Flag("display", p.Display),
	}

	// insecure mode
	for k, v := range insecureChromeFlags(p.Insecure) {
		opts = append(opts, chromedp.Flag(k, v))
	}

	// custom
	for k, v := range p.ChromeFlags {
		opts = append(opts, chromedp.Flag(k, v))
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), opts...)

	var err error
	var retryable bool
	for i := range chromeRetries {
		if i > 0 {
			logger.Debugw("relaunching chrome", "attempt", i+1, "after", chromeRetryDelay)
			time.Sleep(chromeRetryDelay)
		}

		chromeCtx, chromeCancel := chromedp.NewContext(allocCtx, chromedp.WithErrorf(chromedpErrorf))
		s.closeChrome = func() {
			chromeCancel()
			allocCancel()
		}

		err, retryable = s.navigate(chromeCtx, chromeCancel, webUrl)
		if !retryable {
			break
		}

		// tear down this Chrome before retrying. Otherwise it stays alive on its
		// error page, auto-reloads the URL ~1s later, and rejoins the room with the
		// same identity as the retry's Chrome, which is evicted as a duplicate identity.
		chromeCancel()
	}

	return err
}

func (s *WebSource) navigate(chromeCtx context.Context, chromeCancel context.CancelFunc, webUrl string) (error, bool) {
	// navigate
	var timeout *time.Timer
	var errString string
	if err := chromedp.Do(chromeCtx,
		chromedp.Func(func(ctx context.Context, _ *chromedp.Target) error {
			logger.Debugw("chrome initialized")
			s.listen(ctx)
			// set page load timeout
			timeout = time.AfterFunc(chromeTimeout, chromeCancel)
			return nil
		}),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			r, err := chromedp.NavigateResponse(webUrl)(ctx, t)
			if err != nil {
				return err
			}
			if r.Status >= 400 {
				return errors.PageLoadError(r.StatusText)
			}
			return nil
		}),
		chromedp.Func(func(_ context.Context, _ *chromedp.Target) error {
			// cancel timer
			timeout.Stop()
			return nil
		}),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			var err error
			errString, err = chromedp.Evaluate[string](`
				if (document.querySelector('div.error')) {
					document.querySelector('div.error').innerText;
				} else {
					''
				}`)(ctx, t)
			return err
		}),
	); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			logger.Warnw("navigation timed out, retrying", nil)
			return errors.PageLoadError("timed out"), true
		}
		if strings.HasPrefix(err.Error(), chromeFailedToStart) {
			// Usually the X display losing the race with chrome's launch. The
			// allocator holds no per-process state, so the next attempt spawns a
			// fresh browser against a fresh user-data-dir.
			logger.Warnw("chrome failed to start, retrying", nil)
			return errors.ChromeError(err), true
		}
		if strings.Contains(err.Error(), chromeCertVerifierChanged) {
			logger.Warnw("chrome cert verifier changed, retrying", nil)
			return errors.PageLoadError(err.Error()), true
		}
		if strings.Contains(err.Error(), chromeConnectionClosed) {
			logger.Warnw("connection closed, retrying", nil)
			return errors.PageLoadError(err.Error()), true
		}
		return errors.PageLoadError(err.Error()), false
	} else if errString != "" {
		return errors.TemplateError(errString), false
	}

	return nil, false
}

func (s *WebSource) listen(chromeCtx context.Context) {
	handleEvents(chromeCtx, chromedp.Events[jsonv2.Value], runtime.ConsoleAPICalled, s.handleConsoleEvent)

	handleEvents(chromeCtx, chromedp.Events[jsonv2.Value], runtime.ExceptionThrown, func(ev runtime.EventExceptionThrown) {
		if s.chromeLogger != nil {
			if b, err := json.Marshal(ev); err == nil {
				_, _ = s.chromeLogger.Write(append(b, '\n'))
			}
		}
		logger.Debugw("chrome exception", "err", &chromedp.ExceptionError{ExceptionDetails: ev.ExceptionDetails})
	})

	handleEvents(chromeCtx, chromedp.BrowserEvents[jsonv2.Value], target.TargetCrashed, func(ev target.EventTargetCrashed) {
		logger.Errorw("chrome crashed", nil, "targetId", ev.TargetID, "status", ev.Status, "errorCode", ev.ErrorCode)
	})

	handleEvents(chromeCtx, chromedp.Events[jsonv2.Value], inspector.TargetCrashed, func(_ inspector.EventTargetCrashed) {
		logger.Errorw("chrome crashed", nil)
	})
}

func (s *WebSource) handleConsoleEvent(ev runtime.EventConsoleAPICalled) {
	if fields, ok := inboundStatsFields(ev.Args); ok {
		logger.Debugw("chrome: inbound rtp stats", fields...)
		return
	}

	if s.chromeLogger != nil {
		if b, err := json.Marshal(ev); err == nil {
			_, _ = s.chromeLogger.Write(append(b, '\n'))
		}
	}

	for _, arg := range ev.Args {
		var val interface{}
		err := json.Unmarshal(arg.Value, &val)
		if err != nil {
			continue
		}

		switch fmt.Sprint(val) {
		case startRecordingLog:
			if s.startRecordingLogged.CompareAndSwap(false, true) {
				logger.Infow("chrome: START_RECORDING")
			}
			s.startRecording.Break()

		case endRecordingLog:
			logger.Infow("chrome: END_RECORDING")
			s.endRecording.Break()
		}
	}
}

// inboundStatsFields returns the key/value pairs of a console.log(inboundStatsLog, JSON.stringify(stats)) call.
func inboundStatsFields(args []*runtime.RemoteObject) ([]any, bool) {
	if len(args) != 2 || args[0] == nil || args[1] == nil {
		return nil, false
	}
	var tag, body string
	if json.Unmarshal(args[0].Value, &tag) != nil || tag != inboundStatsLog {
		return nil, false
	}
	if json.Unmarshal(args[1].Value, &body) != nil {
		return nil, false
	}
	var stats map[string]any
	if json.Unmarshal([]byte(body), &stats) != nil {
		return nil, false
	}

	fields := make([]any, 0, 2*len(stats))
	for _, k := range slices.Sorted(maps.Keys(stats)) {
		fields = append(fields, k, stats[k])
	}
	return fields, true
}

// handleEvents subscribes to the raw payloads of ev and decodes each one itself, so a payload
// that fails to decode is logged and skipped rather than ending the subscription. The
// subscription is in place when handleEvents returns, and the goroutine exits when the
// context ends or the session closes.
func handleEvents[E any](
	ctx context.Context,
	subscribe func(context.Context, cdp.Event[jsonv2.Value]) iter.Seq2[jsonv2.Value, error],
	ev cdp.Event[E],
	handle func(E),
) {
	events := subscribe(ctx, cdp.Event[jsonv2.Value](ev))
	go func() {
		for raw, err := range events {
			if err != nil {
				return
			}
			var v E
			if err = jsonv2.Unmarshal(raw, &v); err != nil {
				logger.Warnw("failed to decode chrome event", err, "method", ev.Method)
				continue
			}
			handle(v)
		}
	}()
}
