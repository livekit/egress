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
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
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

func (f *fakeResolver) LookupNetIP(ctx context.Context, _, host string) ([]netip.Addr, error) {
	f.looked = append(f.looked, host)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
			_, err := o.AddStream(context.Background(), "", c.url, c.outputType)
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
			_, err := o.AddStream(context.Background(), "", c.url, c.outputType)
			code, _ := psrpc.GetErrorCode(err)
			require.Equal(t, psrpc.Unavailable, code, c.url)
			_, ok := o.Streams.Load(c.url)
			require.False(t, ok, c.url)
		}
	})

	t.Run("caller context", func(t *testing.T) {
		looked := useFakeDNS(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		for _, c := range []destinationCase{
			{"rtmp://public.example/live/key", types.OutputTypeRTMP},
			{"srt://public.example:9000", types.OutputTypeSRT},
		} {
			looked.looked = nil
			o := &StreamConfig{blockPrivateAddresses: true}
			_, err := o.AddStream(ctx, "", c.url, c.outputType)
			require.ErrorContains(t, err, context.Canceled.Error(), c.url)
			require.Equal(t, []string{"public.example"}, looked.looked, c.url)
			_, err = o.AddDestination(ctx, &livekit.StreamDestination{Id: "d1", Url: c.url}, c.outputType)
			require.ErrorContains(t, err, context.Canceled.Error(), c.url)
		}
	})

	t.Run("start request context", func(t *testing.T) {
		looked := useFakeDNS(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		conf := &ServiceConfig{BaseConfig: BaseConfig{
			BlockPrivateStreamAddresses: true,
			TemplateBase:                "http://localhost:7980/",
		}}
		stream := &livekit.StreamOutput{Urls: []string{"rtmp://public.example/live/key"}}
		for _, req := range []*rpc.StartEgressRequest{
			{Request: &rpc.StartEgressRequest_RoomComposite{RoomComposite: &livekit.RoomCompositeEgressRequest{
				RoomName:      "room",
				StreamOutputs: []*livekit.StreamOutput{stream},
			}}},
			{Request: &rpc.StartEgressRequest_RoomComposite{RoomComposite: &livekit.RoomCompositeEgressRequest{
				RoomName:      "room",
				StreamOutputs: []*livekit.StreamOutput{stream},
				FileOutputs:   []*livekit.EncodedFileOutput{{Filepath: "out.mp4"}},
			}}},
			{Request: &rpc.StartEgressRequest_Egress{Egress: &livekit.StartEgressRequest{
				RoomName: "room",
				Source:   &livekit.StartEgressRequest_Media{Media: &livekit.MediaSource{Audio: &livekit.AudioConfig{CaptureAll: true}}},
				Outputs:  []*livekit.Output{{Config: &livekit.Output_Stream{Stream: stream}}},
			}}},
		} {
			looked.looked = nil
			req.EgressId = "EG_startContext"
			req.Token = "token"
			req.WsUrl = "wss://test"
			_, err := GetValidatedPipelineConfig(ctx, conf, req)
			require.ErrorContains(t, err, context.Canceled.Error(), "%T", req.Request)
			require.Equal(t, []string{"public.example"}, looked.looked, "%T", req.Request)
		}
	})

	t.Run("srt secrets not in errors", func(t *testing.T) {
		useFakeDNS(t)
		for _, url := range []string{
			"srt://10.0.0.1:9000?streamid=stream-key-123&passphrase=hunter2hunter2",
			"srt://internal.example:9000?streamid=stream-key-123&passphrase=hunter2hunter2",
			"srt://public.example:9000?streamid=stream-key-123&passphrase=hunter2hunter2&mode=listener",
		} {
			o := &StreamConfig{blockPrivateAddresses: true}
			_, err := o.AddStream(context.Background(), "", url, types.OutputTypeSRT)
			require.Error(t, err, url)
			require.NotContains(t, err.Error(), "hunter2", url)
			require.NotContains(t, err.Error(), "stream-key-123", url)
		}
	})

	t.Run("allowed", func(t *testing.T) {
		looked := useFakeDNS(t)
		for _, c := range []struct {
			url        string
			outputType types.OutputType
			dial       string
		}{
			{"rtmp://public.example/live/key", types.OutputTypeRTMP, "rtmp://public.example/live/key"},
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
			stream, err := o.AddStream(context.Background(), "", c.url, c.outputType)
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

		_, err := p.getStreamConfig(context.Background(), types.OutputTypeRTMP, []string{"rtmp://internal.example/live/key"}, nil)
		require.Error(t, err)
		_, err = p.getStreamConfig(context.Background(), types.OutputTypeRTMP, nil, []*livekit.StreamDestination{
			{Id: "d1", Url: "rtmp://10.0.0.1/live/key"},
		})
		require.Error(t, err)

		conf, err := p.getStreamConfig(context.Background(), types.OutputTypeRTMP, []string{"rtmp://public.example/live/key"}, nil)
		require.NoError(t, err)
		_, err = conf.AddStream(context.Background(), "", "rtmp://10.0.0.1/live/key", types.OutputTypeRTMP)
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
			stream, err := o.AddStream(context.Background(), "", c.url, c.outputType)
			require.NoError(t, err, c.url)
			require.Equal(t, c.url, stream.DialUrl, c.url)
		}
		require.Empty(t, looked.looked)
	})
}

func TestStreamLookupFailure(t *testing.T) {
	conf := &ServiceConfig{BaseConfig: BaseConfig{
		BlockPrivateStreamAddresses: true,
		TemplateBase:                "http://localhost:7980/",
	}}
	roomComposite := func(stream *livekit.StreamOutput, files ...*livekit.EncodedFileOutput) *rpc.StartEgressRequest {
		return &rpc.StartEgressRequest{Request: &rpc.StartEgressRequest_RoomComposite{RoomComposite: &livekit.RoomCompositeEgressRequest{
			RoomName:      "room",
			StreamOutputs: []*livekit.StreamOutput{stream},
			FileOutputs:   files,
		}}}
	}
	egress := func(stream *livekit.StreamOutput, files ...*livekit.FileOutput) *rpc.StartEgressRequest {
		outputs := []*livekit.Output{{Config: &livekit.Output_Stream{Stream: stream}}}
		for _, f := range files {
			outputs = append(outputs, &livekit.Output{Config: &livekit.Output_File{File: f}})
		}
		return &rpc.StartEgressRequest{Request: &rpc.StartEgressRequest_Egress{Egress: &livekit.StartEgressRequest{
			RoomName: "room",
			Source:   &livekit.StartEgressRequest_Media{Media: &livekit.MediaSource{Audio: &livekit.AudioConfig{CaptureAll: true}}},
			Outputs:  outputs,
		}}}
	}
	validate := func(req *rpc.StartEgressRequest) (*PipelineConfig, error) {
		req.EgressId = "EG_lookupFailure"
		req.Token = "token"
		req.WsUrl = "wss://test"
		return GetValidatedPipelineConfig(context.Background(), conf, req)
	}
	// failed maps each failed host to text its error must contain.
	requireStreams := func(t *testing.T, p *PipelineConfig, connected []string, failed map[string]string) {
		t.Helper()
		var got []string
		if o := p.GetStreamConfig(); o != nil {
			o.Streams.Range(func(url, _ any) bool {
				got = append(got, url.(string))
				return true
			})
		} else {
			require.Empty(t, connected, "no stream output was registered")
		}
		require.ElementsMatch(t, connected, got)

		require.Len(t, p.Info.StreamResults, len(connected)+len(failed))
		var failedHosts []string
		for _, info := range p.Info.StreamResults {
			u, err := url.Parse(info.Url)
			require.NoError(t, err)
			want, ok := failed[u.Hostname()]
			if !ok {
				require.Equal(t, livekit.StreamInfo_ACTIVE, info.Status, info.Url)
				continue
			}
			failedHosts = append(failedHosts, u.Hostname())
			require.Equal(t, livekit.StreamInfo_FAILED, info.Status, info.Url)
			require.Contains(t, info.Error, info.Url)
			require.Contains(t, info.Error, want, info.Url)
			require.NotContains(t, info.Error, "/key")
			require.NotZero(t, info.EndedAt, info.Url)
		}
		require.Len(t, failedHosts, len(failed))
	}
	const (
		unresolved  = "host did not resolve"
		unavailable = "host lookup unavailable"
	)

	t.Run("unresolved host fails only its stream", func(t *testing.T) {
		useFakeDNS(t)
		p, err := validate(roomComposite(&livekit.StreamOutput{Urls: []string{
			"rtmp://public.example/live/key",
			"rtmp://unresolvable.example/live/key",
		}}))
		require.NoError(t, err)
		require.Equal(t, int32(1), p.OutputCount.Load())
		requireStreams(t, p, []string{"rtmp://public.example/live/key"},
			map[string]string{"unresolvable.example": unresolved})
	})

	t.Run("unavailable lookup fails only its stream", func(t *testing.T) {
		useFakeDNS(t)
		p, err := validate(egress(&livekit.StreamOutput{Urls: []string{
			"rtmp://timeout.example/live/key",
			"rtmp://public.example/live/key",
		}}))
		require.NoError(t, err)
		require.Equal(t, int32(1), p.OutputCount.Load())
		requireStreams(t, p, []string{"rtmp://public.example/live/key"},
			map[string]string{"timeout.example": unavailable})
	})

	t.Run("each failed stream keeps its own error", func(t *testing.T) {
		useFakeDNS(t)
		for _, req := range []*rpc.StartEgressRequest{
			roomComposite(&livekit.StreamOutput{Urls: []string{
				"rtmp://unresolvable.example/live/key",
				"rtmp://public.example/live/key",
				"rtmp://timeout.example/live/key",
			}}),
			egress(&livekit.StreamOutput{Urls: []string{
				"rtmp://timeout.example/live/key",
				"rtmp://public.example/live/key",
				"rtmp://unresolvable.example/live/key",
			}}),
		} {
			p, err := validate(req)
			require.NoError(t, err, "%T", req.Request)
			requireStreams(t, p, []string{"rtmp://public.example/live/key"}, map[string]string{
				"unresolvable.example": unresolved,
				"timeout.example":      unavailable,
			})
		}
	})

	t.Run("failed destination keeps its id", func(t *testing.T) {
		useFakeDNS(t)
		p, err := validate(roomComposite(&livekit.StreamOutput{Destinations: []*livekit.StreamDestination{
			{Id: "good", Url: "srt://public.example:9000"},
			{Id: "bad", Url: "srt://unresolvable.example:9000"},
		}}))
		require.NoError(t, err)
		require.Equal(t, int32(1), p.OutputCount.Load())
		var ids []string
		for _, info := range p.Info.StreamResults {
			ids = append(ids, info.Id+"/"+info.Status.String())
		}
		require.ElementsMatch(t, []string{"good/ACTIVE", "bad/FAILED"}, ids)
	})

	t.Run("other outputs start without a stream output", func(t *testing.T) {
		useFakeDNS(t)
		for _, req := range []*rpc.StartEgressRequest{
			roomComposite(
				&livekit.StreamOutput{Urls: []string{"rtmp://unresolvable.example/live/key", "rtmp://timeout.example/live/key"}},
				&livekit.EncodedFileOutput{Filepath: "out.mp4"},
			),
			egress(
				&livekit.StreamOutput{Urls: []string{"rtmp://unresolvable.example/live/key", "rtmp://timeout.example/live/key"}},
				&livekit.FileOutput{Filepath: "out.mp4"},
			),
		} {
			p, err := validate(req)
			require.NoError(t, err, "%T", req.Request)
			require.Nil(t, p.GetStreamConfig(), "%T", req.Request)
			require.Equal(t, int32(1), p.OutputCount.Load(), "%T", req.Request)
			requireStreams(t, p, nil, map[string]string{
				"unresolvable.example": unresolved,
				"timeout.example":      unavailable,
			})
		}
	})

	t.Run("failed stream does not choose the file codec", func(t *testing.T) {
		useFakeDNS(t)
		for _, req := range []*rpc.StartEgressRequest{
			{Request: &rpc.StartEgressRequest_RoomComposite{RoomComposite: &livekit.RoomCompositeEgressRequest{
				RoomName:      "room",
				AudioOnly:     true,
				StreamOutputs: []*livekit.StreamOutput{{Urls: []string{"rtmp://unresolvable.example/live/key"}}},
				FileOutputs:   []*livekit.EncodedFileOutput{{FileType: livekit.EncodedFileType_OGG, Filepath: "out.ogg"}},
			}}},
			egress(
				&livekit.StreamOutput{Destinations: []*livekit.StreamDestination{{Id: "d1", Url: "srt://unresolvable.example:9000"}}},
				&livekit.FileOutput{FileType: livekit.EncodedFileType_OGG, Filepath: "out.ogg"},
			),
		} {
			p, err := validate(req)
			require.NoError(t, err, "%T", req.Request)
			require.Nil(t, p.GetStreamConfig(), "%T", req.Request)
			require.Equal(t, types.MimeTypeOpus, p.AudioOutCodec, "%T", req.Request)
		}
	})

	t.Run("refused when no output is left", func(t *testing.T) {
		useFakeDNS(t)
		for _, c := range []struct {
			req  *rpc.StartEgressRequest
			code psrpc.ErrorCode
		}{
			{roomComposite(&livekit.StreamOutput{Urls: []string{"rtmp://unresolvable.example/live/key"}}), psrpc.InvalidArgument},
			{egress(&livekit.StreamOutput{Urls: []string{"rtmp://unresolvable.example/live/key"}}), psrpc.InvalidArgument},
			{roomComposite(&livekit.StreamOutput{Urls: []string{
				"rtmp://unresolvable.example/live/key",
				"rtmp://timeout.example/live/key",
			}}), psrpc.InvalidArgument},
			{egress(&livekit.StreamOutput{Urls: []string{"srt://timeout.example:9000"}}), psrpc.Unavailable},
		} {
			_, err := validate(c.req)
			require.Equal(t, c.code, lookupErrorCode(err), "%T", c.req.Request)
		}
	})

	t.Run("duplicate urls are refused", func(t *testing.T) {
		for _, req := range []*rpc.StartEgressRequest{
			roomComposite(&livekit.StreamOutput{Destinations: []*livekit.StreamDestination{
				{Id: "d1", Url: "srt://public.example:9000"},
				{Id: "d2", Url: "srt://public.example:9000"},
			}}),
			egress(&livekit.StreamOutput{Urls: []string{
				"rtmp://public.example/live/key",
				"rtmp://public.example/live/key",
			}}),
		} {
			// the second lookup of a host would fail
			r := &answerOnceResolver{seen: make(map[string]bool)}
			prev := destinationResolver
			destinationResolver = r
			_, err := validate(req)
			destinationResolver = prev
			require.ErrorContains(t, err, "duplicate stream url", "%T", req.Request)
			require.Equal(t, []string{"public.example"}, r.looked, "%T", req.Request)
		}

		useFakeDNS(t)
		for _, req := range []*rpc.StartEgressRequest{
			roomComposite(&livekit.StreamOutput{Urls: []string{
				"rtmp://unresolvable.example/live/key",
				"rtmp://unresolvable.example/live/key",
			}}, &livekit.EncodedFileOutput{Filepath: "out.mp4"}),
			egress(&livekit.StreamOutput{Destinations: []*livekit.StreamDestination{
				{Id: "d1", Url: "srt://unresolvable.example:9000"},
				{Id: "d2", Url: "srt://unresolvable.example:9000"},
			}}, &livekit.FileOutput{Filepath: "out.mp4"}),
		} {
			_, err := validate(req)
			require.ErrorContains(t, err, "duplicate stream url", "%T", req.Request)
		}
	})

	t.Run("private address refuses the request", func(t *testing.T) {
		useFakeDNS(t)
		for _, req := range []*rpc.StartEgressRequest{
			roomComposite(&livekit.StreamOutput{Urls: []string{
				"rtmp://public.example/live/key",
				"rtmp://unresolvable.example/live/key",
				"rtmp://internal.example/live/key",
			}}),
			egress(&livekit.StreamOutput{Urls: []string{"rtmp://public.example/live/key", "rtmp://10.0.0.1/live/key"}}),
			roomComposite(
				&livekit.StreamOutput{Urls: []string{"rtmp://internal.example/live/key"}},
				&livekit.EncodedFileOutput{Filepath: "out.mp4"},
			),
		} {
			_, err := validate(req)
			require.ErrorContains(t, err, "blocked destination address", "%T", req.Request)
		}
	})

	t.Run("update stream returns the lookup error", func(t *testing.T) {
		useFakeDNS(t)
		p, err := validate(roomComposite(&livekit.StreamOutput{Urls: []string{
			"rtmp://public.example/live/key",
			"rtmp://unresolvable.example/live/key",
		}}))
		require.NoError(t, err)
		o := p.GetStreamConfig()

		// a url that failed at start can be added again
		stream, err := o.AddStream(context.Background(), "", "rtmp://unresolvable.example/live/key", types.OutputTypeRTMP)
		require.Nil(t, stream)
		var lookupErr *StreamLookupError
		require.ErrorAs(t, err, &lookupErr)
		require.Equal(t, livekit.StreamInfo_FAILED, lookupErr.Stream.StreamInfo.Status)
		require.Equal(t, psrpc.InvalidArgument, lookupErrorCode(err))
		_, ok := o.Streams.Load("rtmp://unresolvable.example/live/key")
		require.False(t, ok)
	})
}

// answerOnceResolver answers the first lookup of each host from fakeDNS and times out after that.
type answerOnceResolver struct {
	fakeResolver
	seen map[string]bool
}

func (r *answerOnceResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if r.seen[host] {
		r.looked = append(r.looked, host)
		return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
	}
	r.seen[host] = true
	return r.fakeResolver.LookupNetIP(ctx, network, host)
}

// recoveringResolver times out on the first lookup of each host and answers from fakeDNS after that.
type recoveringResolver struct {
	fakeResolver
	seen map[string]bool
}

func (r *recoveringResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if !r.seen[host] {
		r.seen[host] = true
		r.looked = append(r.looked, host)
		return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
	}
	return r.fakeResolver.LookupNetIP(ctx, network, host)
}

func TestStreamLookupFailureReachesHandler(t *testing.T) {
	r := &recoveringResolver{seen: make(map[string]bool)}
	prev := destinationResolver
	destinationResolver = r
	t.Cleanup(func() { destinationResolver = prev })

	conf := &ServiceConfig{BaseConfig: BaseConfig{
		BlockPrivateStreamAddresses: true,
		TemplateBase:                "http://localhost:7980/",
	}}
	for _, req := range []*rpc.StartEgressRequest{
		{Request: &rpc.StartEgressRequest_RoomComposite{RoomComposite: &livekit.RoomCompositeEgressRequest{
			RoomName:      "room",
			StreamOutputs: []*livekit.StreamOutput{{Urls: []string{"rtmp://public.example/live/key"}}},
			FileOutputs:   []*livekit.EncodedFileOutput{{Filepath: "out.mp4"}},
		}}},
		{Request: &rpc.StartEgressRequest_Egress{Egress: &livekit.StartEgressRequest{
			RoomName: "room",
			Source:   &livekit.StartEgressRequest_Media{Media: &livekit.MediaSource{Audio: &livekit.AudioConfig{CaptureAll: true}}},
			Outputs: []*livekit.Output{
				{Config: &livekit.Output_Stream{Stream: &livekit.StreamOutput{Destinations: []*livekit.StreamDestination{
					{Id: "d1", Url: "srt://public6.example:9000"},
				}}}},
				{Config: &livekit.Output_File{File: &livekit.FileOutput{Filepath: "out.ogg"}}},
			},
		}}},
	} {
		req.EgressId = "EG_handlerLookup"
		req.Token = "token"
		req.WsUrl = "wss://test"

		validated, err := GetValidatedPipelineConfig(context.Background(), conf, req)
		require.NoError(t, err, "%T", req.Request)
		require.Len(t, validated.StreamLookupFailures, 1, "%T", req.Request)
		failedInfo := validated.Info.StreamResults[0]
		require.Equal(t, livekit.StreamInfo_FAILED, failedInfo.Status)

		base := conf.BaseConfig
		base.Logging = &logger.Config{Level: "info"}
		body, err := yaml.Marshal(NewHandlerConfig(base, "EGH_handlerLookup", t.TempDir(), validated))
		require.NoError(t, err)
		looked := len(r.looked)

		handler, err := NewPipelineConfig(string(body), req)
		require.NoError(t, err, "%T", req.Request)
		require.Equal(t, looked, len(r.looked), "handler looked up a failed stream again")
		require.Nil(t, handler.GetStreamConfig(), "%T", req.Request)
		require.Equal(t, int32(1), handler.OutputCount.Load(), "%T", req.Request)
		require.Len(t, handler.Info.StreamResults, 1)
		got := handler.Info.StreamResults[0]
		require.Equal(t, livekit.StreamInfo_FAILED, got.Status)
		require.Equal(t, failedInfo.Url, got.Url)
		require.Equal(t, failedInfo.Id, got.Id)
		require.Equal(t, failedInfo.Error, got.Error)
	}
}

// blockingResolver holds the first lookup until release is closed, then answers from fakeDNS.
type blockingResolver struct {
	fakeResolver
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (r *blockingResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if r.calls.Add(1) == 1 {
		close(r.started)
		<-r.release
	}
	return r.fakeResolver.LookupNetIP(ctx, network, host)
}

func TestAddStreamDuringLookup(t *testing.T) {
	r := &blockingResolver{started: make(chan struct{}), release: make(chan struct{})}
	prev := destinationResolver
	destinationResolver = r
	t.Cleanup(func() { destinationResolver = prev })

	const streamUrl = "rtmp://public.example/live/key"
	o := &StreamConfig{blockPrivateAddresses: true}
	waiting := make(chan error, 1)
	go func() {
		_, err := o.AddStream(context.Background(), "first", streamUrl, types.OutputTypeRTMP)
		waiting <- err
	}()
	select {
	case <-r.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first lookup did not start")
	}

	added, err := o.AddStream(context.Background(), "second", streamUrl, types.OutputTypeRTMP)
	require.NoError(t, err)
	close(r.release)

	select {
	case err = <-waiting:
		require.ErrorContains(t, err, "duplicate stream url")
	case <-time.After(5 * time.Second):
		t.Fatal("first add did not return")
	}
	stored, ok := o.Streams.Load(streamUrl)
	require.True(t, ok)
	require.Same(t, added, stored)

	// the refused add does not keep its destination id
	_, err = o.AddStream(context.Background(), "first", "rtmp://public6.example/live/key", types.OutputTypeRTMP)
	require.NoError(t, err)
}

func lookupErrorCode(err error) psrpc.ErrorCode {
	code, _ := psrpc.GetErrorCode(err)
	return code
}
