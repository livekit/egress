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

package config

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/psrpc"
)

var fakeDNS = map[string][]string{
	"public.example":   {"93.184.216.34"},
	"public6.example":  {"2606:2800:220:1:248:1893:25c8:1946"},
	"internal.example": {"10.96.0.10"},
	"metadata.example": {"169.254.169.254"},
	"mixed.example":    {"93.184.216.34", "10.0.0.7"},
	"mapped.example":   {"::ffff:127.0.0.1"},
}

type fakeResolver struct {
	looked []string
}

func (f *fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	f.looked = append(f.looked, host)
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr}, nil
	}
	if host == "timeout.example" {
		return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
	}
	answers, ok := fakeDNS[host]
	if !ok {
		return nil, fmt.Errorf("no such host %s", host)
	}
	addrs := make([]netip.Addr, 0, len(answers))
	for _, a := range answers {
		addrs = append(addrs, netip.MustParseAddr(a))
	}
	return addrs, nil
}

// useFakeDNS answers lookups from fakeDNS and records the hosts looked up.
func useFakeDNS(t *testing.T) *fakeResolver {
	f := &fakeResolver{}
	prev := destinationResolver
	destinationResolver = f
	t.Cleanup(func() { destinationResolver = prev })
	return f
}

type destinationCase struct {
	url        string
	outputType types.OutputType
}

var refusedDestinations = []destinationCase{
	{"rtmp://127.0.0.1/live/key", types.OutputTypeRTMP},
	{"rtmp://10.0.0.1:1935/live/key", types.OutputTypeRTMP},
	{"rtmp://[::1]/live/key", types.OutputTypeRTMP},
	{"rtmp://localhost/live/key", types.OutputTypeRTMP},
	{"rtmp://stream.localhost/live/key", types.OutputTypeRTMP},
	{"rtmp://internal.example/live/key", types.OutputTypeRTMP},
	{"rtmps://metadata.example/live/key", types.OutputTypeRTMP},
	{"rtmp://mixed.example/live/key", types.OutputTypeRTMP},
	{"rtmp://mapped.example/live/key", types.OutputTypeRTMP},
	{"rtmp://127.1/live/key", types.OutputTypeRTMP},
	{"rtmp://unresolvable.example/live/key", types.OutputTypeRTMP},
	{"srt://127.0.0.1:9000", types.OutputTypeSRT},
	{"srt://internal.example:9000?streamid=a", types.OutputTypeSRT},
	{"srt://mixed.example:9000", types.OutputTypeSRT},
	{"srt://:9000", types.OutputTypeSRT},
	{"srt://public.example:9000?mode=listener", types.OutputTypeSRT},
	{"srt://public.example:9000?mode=rendezvous", types.OutputTypeSRT},
	{"srt://public.example:9000?localport=7888", types.OutputTypeSRT},
	{"srt://public.example:9000?localaddress=10.0.0.1", types.OutputTypeSRT},
	{"srt://public.example:9000?bindtodevice=eth0", types.OutputTypeSRT},
	{"srt://public.example:9000?streamid=a&streamid=b", types.OutputTypeSRT},
	{"srt://public.example:9000?streamid", types.OutputTypeSRT},
	{"ws://127.0.0.1:9300/ingest", types.OutputTypeRaw},
	{"wss://localhost/ingest", types.OutputTypeRaw},
	{"ws:///ingest", types.OutputTypeRaw},
}

func TestBlockPrivateStreamDestinations(t *testing.T) {
	t.Run("on", func(t *testing.T) {
		useFakeDNS(t)
		for _, c := range refusedDestinations {
			o := &StreamConfig{blockPrivateAddresses: true}
			_, err := o.AddStream("", c.url, c.outputType)
			code, _ := psrpc.GetErrorCode(err)
			require.Equal(t, psrpc.InvalidArgument, code, c.url)
			_, ok := o.Streams.Load(c.url)
			require.False(t, ok, c.url)
		}
	})

	t.Run("lookup unavailable", func(t *testing.T) {
		useFakeDNS(t)
		for _, c := range []destinationCase{
			{"rtmp://timeout.example/live/key", types.OutputTypeRTMP},
			{"srt://timeout.example:9000", types.OutputTypeSRT},
		} {
			o := &StreamConfig{blockPrivateAddresses: true}
			_, err := o.AddStream("", c.url, c.outputType)
			code, _ := psrpc.GetErrorCode(err)
			require.Equal(t, psrpc.Unavailable, code, c.url)
			_, ok := o.Streams.Load(c.url)
			require.False(t, ok, c.url)
		}
	})

	t.Run("allowed", func(t *testing.T) {
		looked := useFakeDNS(t)
		for _, c := range []struct {
			url        string
			outputType types.OutputType
			dial       string
		}{
			{"rtmp://public.example/live/key", types.OutputTypeRTMP, "rtmp://93.184.216.34/live/key"},
			{"rtmp://public.example:1936/live/key?x=a%2Fb", types.OutputTypeRTMP, "rtmp://93.184.216.34:1936/live/key?x=a%2Fb"},
			{"rtmp://public.example/live/key live=1", types.OutputTypeRTMP, "rtmp://93.184.216.34/live/key live=1"},
			{"rtmp://user:pass@public.example/live/key", types.OutputTypeRTMP, "rtmp://user:pass@93.184.216.34/live/key"},
			{"rtmp://public6.example/live/key", types.OutputTypeRTMP, "rtmp://[2606:2800:220:1:248:1893:25c8:1946]/live/key"},
			{"rtmp://93.184.216.34/live/key", types.OutputTypeRTMP, "rtmp://93.184.216.34/live/key"},
			{"rtmps://public.example:443/live/key", types.OutputTypeRTMP, "rtmps://public.example:443/live/key"},
			{"mux://key", types.OutputTypeRTMP, "rtmps://global-live.mux.com:443/app/key"},
			{"srt://public.example:9000", types.OutputTypeSRT, "srt://93.184.216.34:9000"},
			{
				"srt://public.example:9000?mode=caller&streamid=a%26b&passphrase=p+q&latency=200",
				types.OutputTypeSRT,
				"srt://93.184.216.34:9000?mode=caller&streamid=a%26b&passphrase=p%2Bq&latency=200",
			},
			{"srt://public6.example:9000?streamid=a", types.OutputTypeSRT, "srt://[2606:2800:220:1:248:1893:25c8:1946]:9000?streamid=a"},
			{"srt://93.184.216.34:9000", types.OutputTypeSRT, "srt://93.184.216.34:9000"},
			{"srt://public.example:9000?streamid=a&pkt_size=1316", types.OutputTypeSRT, "srt://93.184.216.34:9000?streamid=a"},
			{"ws://public.example/ingest", types.OutputTypeRaw, "ws://public.example/ingest"},
		} {
			looked.looked = nil
			o := &StreamConfig{blockPrivateAddresses: true}
			stream, err := o.AddStream("", c.url, c.outputType)
			require.NoError(t, err, c.url)
			require.Equal(t, c.dial, stream.DialUrl, c.url)
			if c.url == "mux://key" {
				require.Empty(t, looked.looked, "mux host was looked up")
			} else {
				require.Equal(t, c.url, stream.ParsedUrl, c.url)
				require.Equal(t, stream.RedactedUrl, stream.StreamInfo.Url, c.url)
			}
			if c.outputType == types.OutputTypeSRT {
				found, err := o.GetStream(c.url)
				require.NoError(t, err, c.url)
				require.Same(t, stream, found, c.url)
			}
		}
	})

	t.Run("request urls", func(t *testing.T) {
		useFakeDNS(t)
		p := &PipelineConfig{BaseConfig: BaseConfig{BlockPrivateStreamAddresses: true}}

		_, err := p.getStreamConfig(types.OutputTypeRTMP, []string{"rtmp://internal.example/live/key"}, nil)
		require.Error(t, err)
		_, err = p.getStreamConfig(types.OutputTypeRTMP, nil, []*livekit.StreamDestination{
			{Id: "d1", Url: "rtmp://10.0.0.1/live/key"},
		})
		require.Error(t, err)

		conf, err := p.getStreamConfig(types.OutputTypeRTMP, []string{"rtmp://public.example/live/key"}, nil)
		require.NoError(t, err)
		_, err = conf.AddStream("", "rtmp://10.0.0.1/live/key", types.OutputTypeRTMP)
		require.Error(t, err)
	})

	t.Run("off", func(t *testing.T) {
		looked := useFakeDNS(t)
		for _, c := range []destinationCase{
			{"rtmp://127.0.0.1/live/key", types.OutputTypeRTMP},
			{"rtmp://internal.example/live/key", types.OutputTypeRTMP},
			{"srt://127.0.0.1:9000?mode=listener&pkt_size=1316", types.OutputTypeSRT},
			{"ws://127.0.0.1:9300/ingest", types.OutputTypeRaw},
		} {
			o := &StreamConfig{}
			stream, err := o.AddStream("", c.url, c.outputType)
			require.NoError(t, err, c.url)
			require.Equal(t, c.url, stream.DialUrl, c.url)
		}
		require.Empty(t, looked.looked)
	})
}
