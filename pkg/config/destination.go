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
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"

	egerrors "github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/utils/netguard"
)

var destinationResolver netguard.Resolver = net.DefaultResolver

var errMissingHost = errors.New("missing host")

// checkStreamDestination refuses a stream url that points at a local or
// internal address, and returns the url the sink should connect to.
func checkStreamDestination(ctx context.Context, rawUrl string, outputType types.OutputType) (string, error) {
	if outputType == types.OutputTypeSRT {
		return netguard.PinSRTURL(ctx, destinationResolver, rawUrl)
	}

	u, err := url.Parse(rawUrl)
	if err != nil {
		return "", err
	}
	host := u.Hostname()
	if host == "" {
		return "", errMissingHost
	}

	switch outputType {
	case types.OutputTypeRTMP:
		var addr netip.Addr
		if addr, err = netguard.ResolveHost(ctx, destinationResolver, host); err != nil {
			return "", err
		}
		// rtmps keeps the name for certificate checks.
		if u.Scheme == "rtmp" {
			return replaceHost(rawUrl, u, addr), nil
		}
	default:
		// websocket outputs are checked by the dialer when they connect
		if err = netguard.CheckHost(host); err != nil {
			return "", err
		}
	}
	return rawUrl, nil
}

// replaceHost swaps the host in rawUrl for addr and leaves the rest of the url
// as written, since stream keys may hold characters url.URL would re-escape.
func replaceHost(rawUrl string, u *url.URL, addr netip.Addr) string {
	prefix := len(u.Scheme) + len("://")
	rest := rawUrl[prefix:]
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	userinfo := rest[:strings.LastIndex(rest[:end], "@")+1]

	addr = addr.Unmap()
	hostport := addr.String()
	if port := u.Port(); port != "" {
		hostport = net.JoinHostPort(hostport, port)
	} else if addr.Is6() {
		hostport = "[" + hostport + "]"
	}
	return rawUrl[:prefix] + userinfo + hostport + rest[end:]
}

func destinationError(redactedUrl string, err error) error {
	if errors.Is(err, netguard.ErrResolverUnavailable) {
		return egerrors.ErrUrlLookupUnavailable(redactedUrl, err.Error())
	}
	return egerrors.ErrInvalidUrl(redactedUrl, err.Error())
}
