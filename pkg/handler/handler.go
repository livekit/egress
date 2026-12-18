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

package handler

import (
	"context"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/frostbyte73/core"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/grpc"

	"go.opentelemetry.io/otel"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/ipc"
	"github.com/livekit/egress/pkg/pipeline"
	"github.com/livekit/egress/pkg/stats"
)

type Handler struct {
	ipc.UnimplementedEgressHandlerServer

	conf             *config.PipelineConfig
	controller       *pipeline.Controller
	ipcHandlerServer *grpc.Server
	ipcServiceClient ipc.EgressServiceClient
	initialized      core.Fuse
	kill             core.Fuse

	newPipeline   PipelineFactory
	filterMetrics func([]*dto.MetricFamily) []*dto.MetricFamily
}

var (
	tracer = otel.Tracer("github.com/livekit/egress/pkg/handler")
)

// PipelineFactory builds the pipeline controller the handler runs
type PipelineFactory func(ctx context.Context, conf *config.PipelineConfig, ipcClient ipc.EgressServiceClient) (*pipeline.Controller, error)

// Option configures a Handler
type Option func(*Handler)

// WithPipeline replaces pipeline.New as the handler's pipeline constructor
func WithPipeline(f PipelineFactory) Option {
	return func(h *Handler) {
		h.newPipeline = f
	}
}

// WithMetricsFilter replaces stats.FilterHandlerFamilies as the filter applied to scraped handler metrics
func WithMetricsFilter(f func([]*dto.MetricFamily) []*dto.MetricFamily) Option {
	return func(h *Handler) {
		h.filterMetrics = f
	}
}

func NewHandler(conf *config.PipelineConfig, opts ...Option) (*Handler, error) {
	// The service already exposes go_* / process_* — leaving these registered
	// causes prometheus.Gatherers.Gather to reject the scrape as duplicate.
	prometheus.Unregister(collectors.NewGoCollector())
	prometheus.Unregister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	ipcClient, err := ipc.NewServiceClient(path.Join(config.TmpDir, conf.NodeID))
	if err != nil {
		return nil, err
	}

	conf.StorageObserver = &ipcStorageObserver{client: ipcClient}

	h := &Handler{
		conf:             conf,
		ipcHandlerServer: grpc.NewServer(),
		ipcServiceClient: ipcClient,
		newPipeline:      pipeline.New,
		filterMetrics:    stats.FilterHandlerFamilies,
	}
	for _, opt := range opts {
		opt(h)
	}

	ipc.RegisterEgressHandlerServer(h.ipcHandlerServer, h)
	if err = ipc.StartHandlerListener(h.ipcHandlerServer, path.Join(config.TmpDir, conf.HandlerID)); err != nil {
		return nil, err
	}

	_, err = h.ipcServiceClient.HandlerReady(context.Background(), &ipc.HandlerReadyRequest{EgressId: conf.Info.EgressId})
	if err != nil {
		logger.Errorw("failed to notify service", err)
		return nil, err
	}

	return h, nil
}

func (h *Handler) Run() {
	ctx, span := tracer.Start(context.Background(), "Handler.Run")
	defer span.End()

	defer h.ipcHandlerServer.Stop()

	var err error
	egressID := h.conf.Info.EgressId

	if h.shouldInjectEgressFailure() {
		logger.Infow("injecting egress failure", "egressID", egressID)
		err = errors.New("test failure injection")
		h.conf.Info.SetFailed(err)
		_, err = h.ipcServiceClient.HandlerUpdate(context.Background(), h.conf.Info)
		if err != nil {
			logger.Errorw("egress update ipc call failed", err, "egressID", egressID)
		}
		return
	}

	h.controller, err = h.newPipeline(context.Background(), h.conf, h.ipcServiceClient)
	h.initialized.Break()
	if err != nil {
		h.conf.Info.SetFailed(err)
		_, err = h.ipcServiceClient.HandlerUpdate(context.Background(), h.conf.Info)
		if err != nil {
			logger.Errorw("egress update ipc call failed", err, "egressID", egressID)
		}
		return
	}

	// Replay coordination: signal ready and get timing
	if h.conf.IsReplay && h.conf.Live {
		rctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		resp, err := h.ipcServiceClient.ReplayReady(rctx, &rpc.EgressReadyRequest{
			EgressId: h.conf.Info.EgressId,
		})
		cancel()
		if err != nil {
			h.conf.UpdateInfo(func(info *livekit.EgressInfo) { info.SetFailed(err) })
			_, _ = h.ipcServiceClient.HandlerUpdate(context.Background(), h.conf.InfoSnapshot())
			return
		}
		h.controller.SetReplayTiming(resp.StartAt, resp.DurationMs)
	}

	// start egress
	h.controller.Run(ctx)
	m, err := h.GenerateMetrics(ctx)
	if err != nil {
		logger.Errorw("failed to generate handler metrics", err, "egressID", egressID)
	}

	res := h.controller.InfoSnapshot()
	req := &ipc.HandlerFinishedRequest{
		EgressId: egressID,
		Metrics:  m,
		Info:     res,
	}

	// If a duplicate participant joined with our identity and evicted us from
	// the room, exit without writing a terminal update — another worker is
	// running the same egress and still owns the session.
	if h.controller.IsDuplicateIdentity() {
		duration := time.Duration(0)
		if startedAt := res.StartedAt; startedAt > 0 {
			duration = time.Since(time.Unix(0, startedAt))
		}
		logger.Warnw("duplicate identity, suppressing terminal egress update", nil,
			"egressID", egressID,
			"room_name", h.conf.Info.RoomName,
			"node_id", h.conf.NodeID,
			"duration_ms", duration.Milliseconds(),
			"disconnect_reason", "duplicate identity",
		)
		req.SilentExit = true
		req.Info = nil
	}

	_, err = h.ipcServiceClient.HandlerFinished(ctx, req)
	if err != nil {
		logger.Errorw("egress finished ipc call failed", err, "egressID", egressID)
	}
}

func (h *Handler) Kill() {
	<-h.initialized.Watch()
	if h.controller == nil {
		return
	}
	h.controller.SendEOS(context.Background(), livekit.EndReasonKilled)
}

func (h *Handler) shouldInjectEgressFailure() bool {
	if h.conf.TestOverrides.FailureInjectionRoom == "" {
		return false
	}
	if h.conf.Info.RetryCount > 0 {
		return false
	}
	return strings.Contains(h.conf.Info.RoomName, h.conf.TestOverrides.FailureInjectionRoom)
}

type ipcStorageObserver struct {
	client ipc.EgressServiceClient
}

func (o *ipcStorageObserver) OnStorageEvent(egressID, operation, path string, size, lifetimeDays int64) {
	_, err := o.client.StorageEvent(context.Background(), &ipc.StorageEventRequest{
		EgressId:     egressID,
		Operation:    operation,
		Path:         path,
		Size:         size,
		LifetimeDays: lifetimeDays,
	})
	if err != nil {
		logger.Errorw("storage event ipc call failed", err, "egressID", egressID)
	}
}
