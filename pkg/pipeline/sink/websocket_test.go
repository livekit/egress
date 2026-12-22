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

package sink

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/livekit/protocol/utils/netguard"
)

func TestWebsocketDialerBlocksPrivateAddresses(t *testing.T) {
	var hits atomic.Int32
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Inc()
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(server.Close)

	ipURL := "ws" + strings.TrimPrefix(server.URL, "http")
	nameURL := strings.Replace(ipURL, "127.0.0.1", "localhost", 1)

	dial := func(blockPrivate bool, url string) error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn, _, err := websocketDialer(blockPrivate).DialContext(ctx, url, nil)
		if err == nil {
			_ = conn.Close()
		}
		return err
	}

	for _, url := range []string{ipURL, nameURL} {
		err := dial(true, url)
		require.ErrorIs(t, err, netguard.ErrBlockedAddress, url)
	}
	require.Zero(t, hits.Load(), "a refused dial reached the server")

	require.NoError(t, dial(false, ipURL))
	require.Equal(t, int32(1), hits.Load())
}
