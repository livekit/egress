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

package sink

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/go-gst/go-gst/gst/app"
	"github.com/gorilla/websocket"
	"github.com/linkdata/deadlock"
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/pipeline/builder"
	"github.com/livekit/egress/pkg/pipeline/watchdog"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils/netguard"
	"github.com/livekit/psrpc"
)

const (
	pingPeriod = time.Second * 30

	// writeTimeout bounds every websocket write; without it, a consumer that
	// stops reading blocks the appsink callback and samples accumulate in the
	// unbounded appsink queue for as long as the connection stays up.
	writeTimeout = time.Second * 30
)

type WebsocketSink struct {
	*base

	mu            deadlock.Mutex
	conn          *websocket.Conn
	sinkCallbacks *app.SinkCallbacks
	closed        atomic.Bool
	watch         *watchdog.Destination
}

// websocketDialer refuses internal addresses when blockPrivateAddresses is set,
// and then ignores proxy settings, since a proxy would hide the destination.
func websocketDialer(blockPrivateAddresses bool) *websocket.Dialer {
	if !blockPrivateAddresses {
		return websocket.DefaultDialer
	}
	d := &net.Dialer{Control: netguard.BlockInternal}
	return &websocket.Dialer{
		NetDialContext:   d.DialContext,
		HandshakeTimeout: websocket.DefaultDialer.HandshakeTimeout,
	}
}

func newWebsocketSink(
	p *gstreamer.Pipeline,
	o *config.StreamConfig,
	mimeType types.MimeType,
	callbacks *gstreamer.Callbacks,
	wd *watchdog.Watchdog,
) (*WebsocketSink, error) {

	// set Content-Type header
	header := http.Header{}
	header.Set("Content-Type", string(mimeType))

	var wsUrl string
	o.Streams.Range(func(url, _ any) bool {
		wsUrl = url.(string)
		return false
	})

	conn, resp, err := websocketDialer(o.BlocksPrivateAddresses()).Dial(wsUrl, header)
	if err != nil {
		// The dial error is logged; the egress reports a summary of it.
		logger.Warnw("websocket connection failed", err)
		return nil, psrpc.NewError(psrpc.InvalidArgument, errors.WithReportedMessage(err, websocketDialFailure(resp, err)))
	}

	websocketSink := &WebsocketSink{
		base: &base{},
		conn: conn,
	}
	websocketSink.sinkCallbacks = &app.SinkCallbacks{
		EOSFunc: func(_ *app.Sink) {
			_ = websocketSink.Close()
		},
		NewSampleFunc: func(appSink *app.Sink) gst.FlowReturn {
			// pull the sample that triggered this callback
			sample := appSink.PullSample()
			if sample == nil {
				return gst.FlowOK
			}

			// retrieve the buffer from the sample
			buffer := sample.GetBuffer()
			if buffer == nil {
				return gst.FlowOK
			}

			// map the buffer to READ operation
			samples := buffer.Map(gst.MapRead).Bytes()
			defer buffer.Unmap()

			// send to writer
			_, err = websocketSink.Write(samples)
			if err != nil {
				if err == io.EOF {
					return gst.FlowEOS
				}
				callbacks.OnError(psrpc.NewError(psrpc.Unavailable, errors.MarkDestinationError(
					errors.WithReportedMessage(err, "websocket write failed: "+networkFailure(err)))))
			}

			return gst.FlowOK
		},
	}
	callbacks.AddOnTrackMuted(websocketSink.OnTrackMuted)
	callbacks.AddOnTrackUnmuted(websocketSink.OnTrackUnmuted)

	websocketSink.bin, err = builder.BuildWebsocketBin(p, websocketSink.sinkCallbacks)
	if err != nil {
		return nil, err
	}
	websocketSink.watch = watchInput(wd, websocketSink.bin, types.EgressTypeWebsocket, string(types.EgressTypeWebsocket))
	websocketSink.watch.TrackFirstOutput(watchdog.FirstOutput{})
	if err = p.AddSinkBin(websocketSink.bin); err != nil {
		return nil, err
	}

	return websocketSink, nil
}

// websocketDialFailure reports a failed dial by the handshake's status, or by
// how the connection failed.
func websocketDialFailure(resp *http.Response, err error) string {
	if resp != nil {
		return fmt.Sprintf("websocket connection failed: handshake refused with status %d", resp.StatusCode)
	}
	return "websocket connection failed: " + networkFailure(err)
}

func networkFailure(err error) string {
	if reason := errors.NetworkFailure(err); reason != "" {
		return reason
	}
	return "connection failed"
}

func (s *WebsocketSink) Start() error {
	// override default ping handler to include locking
	s.conn.SetPingHandler(func(appData string) error {
		s.mu.Lock()
		defer s.mu.Unlock()

		_ = s.writeMessageLocked(websocket.PongMessage, []byte(appData))
		return nil
	})

	// read loop is required for the ping handler to receive pings
	go func() {
		errCount := 0
		for {
			_, _, err := s.conn.ReadMessage()
			if s.closed.Load() {
				return
			}
			if err != nil {
				var closeError *websocket.CloseError
				if errors.As(err, &closeError) ||
					errors.Is(err, io.EOF) ||
					strings.HasSuffix(err.Error(), "use of closed network connection") {
					return
				}
				errCount++
			}
			// reads will panic after 1000 errors, break loop before that happens
			if errCount > 100 {
				logger.Errorw("closing websocket reader", err)
				return
			}
		}
	}()

	// write loop for sending pings
	go func() {
		ticker := time.NewTicker(pingPeriod)
		defer ticker.Stop()

		for {
			<-ticker.C
			s.mu.Lock()
			if s.closed.Load() {
				s.mu.Unlock()
				return
			}
			_ = s.writeMessageLocked(websocket.PingMessage, []byte("ping"))
			s.mu.Unlock()
		}
	}()

	return nil
}

func (s *WebsocketSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return 0, io.EOF
	}

	if err := s.writeMessageLocked(websocket.BinaryMessage, p); err != nil {
		return len(p), err
	}
	s.watch.MarkFirstOutput()
	return len(p), nil
}

// writeMessageLocked writes with writeTimeout as the deadline. s.mu must be held.
func (s *WebsocketSink) writeMessageLocked(messageType int, data []byte) error {
	if err := s.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	return s.conn.WriteMessage(messageType, data)
}

func (s *WebsocketSink) OnTrackMuted(_ string) {
	if err := s.writeMutedMessage(true); err != nil {
		logger.Errorw("failed to write mute message", err)
	}
}

func (s *WebsocketSink) OnTrackUnmuted(_ string) {
	if err := s.writeMutedMessage(false); err != nil {
		logger.Errorw("failed to write unmute message", err)
	}
}

type textMessagePayload struct {
	Muted bool `json:"muted"`
}

func (s *WebsocketSink) writeMutedMessage(muted bool) error {
	data, err := json.Marshal(&textMessagePayload{
		Muted: muted,
	})
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return nil
	}

	return s.writeMessageLocked(websocket.TextMessage, data)
}

func (s *WebsocketSink) UploadManifest(_ string) (string, bool, error) {
	return "", false, nil
}

func (s *WebsocketSink) DisableUploads() {}

func (s *WebsocketSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed.Swap(true) {
		logger.Debugw("closing websocket connection")

		// write close message for graceful disconnection
		_ = s.writeMessageLocked(websocket.CloseMessage, nil)

		// terminate connection and close the `closed` channel
		_ = s.conn.Close()
	}

	return nil
}
