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

package stats

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// HandlerMetricPrefix is the family-name prefix of every metric a handler
// exports to the service. Families outside it belong to linked libraries and
// stay inside the handler process.
const HandlerMetricPrefix = "livekit_egress_"

// FilterHandlerFamilies keeps the families a handler owns. The service merges
// handler families across processes and cannot merge foreign gauges that share
// a label set, so nothing outside HandlerMetricPrefix is exported.
func FilterHandlerFamilies(in []*dto.MetricFamily) []*dto.MetricFamily {
	out := make([]*dto.MetricFamily, 0, len(in))
	for _, f := range in {
		if strings.HasPrefix(f.GetName(), HandlerMetricPrefix) {
			out = append(out, f)
		}
	}
	return out
}

// CounterPair names a counter of starts and the counter of their ends; the difference is the number open now.
type CounterPair struct {
	Starts, Ends string
}

// HandlerCounterPairs lists the pairs a handler exports.
var HandlerCounterPairs = []CounterPair{
	{HandlerMetricPrefix + "destinations_attached_total", HandlerMetricPrefix + "destinations_detached_total"},
	{HandlerMetricPrefix + "production_stalls_total", HandlerMetricPrefix + "production_stall_ends_total"},
	{HandlerMetricPrefix + "delivery_stalls_total", HandlerMetricPrefix + "delivery_stall_ends_total"},
	{HandlerMetricPrefix + "tracks_activated_total", HandlerMetricPrefix + "tracks_deactivated_total"},
}

type HandlerMonitor struct {
	uploadsCounter       *prometheus.CounterVec
	uploadsResponseTime  *prometheus.HistogramVec
	backupCounter        *prometheus.CounterVec
	timeToActive         *prometheus.HistogramVec
	timeToFirstOutput    *prometheus.HistogramVec
	firstOutputTimeouts  *prometheus.CounterVec
	finalizationDuration *prometheus.HistogramVec
	streamReconnects     *prometheus.CounterVec
	destinationsAttached *prometheus.CounterVec
	destinationsDetached *prometheus.CounterVec
	productionStalls     *prometheus.CounterVec
	productionStallEnds  *prometheus.CounterVec
	productionStallTime  *prometheus.HistogramVec
	deliveryStalls       *prometheus.CounterVec
	deliveryStallEnds    *prometheus.CounterVec
	deliveryStallTime    *prometheus.HistogramVec
	streamDowntime       *prometheus.CounterVec
	droppedMedia         *prometheus.CounterVec
	tracksActivated      *prometheus.CounterVec
	tracksDeactivated    *prometheus.CounterVec
}

func NewHandlerMonitor(nodeID, clusterID string) *HandlerMonitor {
	return newHandlerMonitor(nodeID, clusterID, prometheus.DefaultRegisterer)
}

func newHandlerMonitor(nodeID, clusterID string, reg prometheus.Registerer) *HandlerMonitor {
	m := &HandlerMonitor{}

	constantLabels := prometheus.Labels{labelNodeID: nodeID, labelClusterID: clusterID}

	m.uploadsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "pipeline_uploads",
		Help:        "Number of uploads per pipeline with type and status labels",
		ConstLabels: constantLabels,
	}, []string{labelType, labelStatus, labelCustomEndpoint}) // type: file, manifest, segment, liveplaylist, playlist; status: success, 4xx, 5xx, internal

	m.uploadsResponseTime = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "pipline_upload_response_time_ms",
		Help:        "A histogram of latencies for upload requests in milliseconds.",
		Buckets:     []float64{10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 15000, 20000, 30000},
		ConstLabels: constantLabels,
	}, []string{labelType, labelStatus, labelCustomEndpoint})

	m.backupCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "backup_storage_writes",
		Help:        "number of writes to backup storage location by output type",
		ConstLabels: constantLabels,
	}, []string{"output_type"})

	m.timeToActive = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "time_to_active_seconds",
		Help:        "Seconds from the start request to ACTIVE by request type and output kinds; an egress that never becomes active is not observed.",
		Buckets:     []float64{0.25, 0.5, 0.75, 1, 1.5, 2, 3, 5, 10, 20, 30, 60, 120, 300},
		ConstLabels: constantLabels,
	}, []string{labelType, labelOutputs})

	m.finalizationDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "finalization_seconds",
		Help:        "Seconds from ENDING to COMPLETE by request type and output kinds; failed and limit-reached endings are not observed.",
		Buckets:     []float64{1, 2, 5, 10, 15, 30, 60, 120, 300, 600, 900, 1800},
		ConstLabels: constantLabels,
	}, []string{labelType, labelOutputs}) // type: request type; outputs: sorted output kinds joined by "+", e.g. file+stream

	m.streamReconnects = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "stream_reconnects_total",
		Help:        "Number of stream destination reconnect attempts by request type.",
		ConstLabels: constantLabels,
	}, []string{labelType})

	destinationLabels := []string{labelType, labelOutputKind} // type: request type; output_kind: file, stream, websocket, segments, images

	m.destinationsAttached = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "destinations_attached_total",
		Help:        "Number of output destinations the production watchdog started watching; minus destinations_detached_total is the number active now.",
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.destinationsDetached = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "destinations_detached_total",
		Help:        "Number of output destinations the production watchdog stopped watching, at removal or at egress end.",
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.productionStalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "production_stalls_total",
		Help:        "Number of times media stopped reaching a destination, from the pipeline stalling or from a blocked sink with no leaky queue in front of it; minus production_stall_ends_total is the number stalled now.",
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.productionStallEnds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "production_stall_ends_total",
		Help:        "Number of production stalls that ended, by recovery or by the destination going away.",
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.productionStallTime = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "production_stall_seconds",
		Help:        "Duration of ended production stalls in seconds, from the last media before the stall to the next.",
		Buckets:     []float64{1, 2, 5, 10, 30, 60, 120, 300, 600, 1800},
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.deliveryStalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "delivery_stalls_total",
		Help:        "Number of times media the pipeline produced stopped reaching a destination on time: a stream disconnected or silent, or segment uploads behind; minus delivery_stall_ends_total is the number delivery-stalled now.",
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.deliveryStallEnds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "delivery_stall_ends_total",
		Help:        "Number of delivery stalls that ended, by recovery, by a production stall taking over or by the destination going away.",
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.deliveryStallTime = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "delivery_stall_seconds",
		Help:        "Duration of ended delivery stalls in seconds; time inside a production stall is not included.",
		Buckets:     []float64{1, 2, 5, 10, 30, 60, 120, 300, 600, 1800},
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.streamDowntime = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "stream_downtime_seconds_total",
		Help:        "Seconds destinations spent delivery-stalled, added while each stall is open.",
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.droppedMedia = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "dropped_media_seconds_total",
		Help:        "Seconds of media dropped inside the pipeline, by where: ahead of the mix (track_queue, mixer), between the mix and the outputs (post_mixer), or on the way to one output (output, with its output_kind).",
		ConstLabels: constantLabels,
	}, []string{labelType, labelMediaKind, labelPoint, labelOutputKind})

	trackLabels := []string{labelType, labelMediaKind} // type: request type; media_kind: audio, video

	m.tracksActivated = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "tracks_activated_total",
		Help:        "Number of times a source track became active: on being added, and on sending media again after a mute or silence. A web source counts as one track per media kind it captures. Minus tracks_deactivated_total is the number active now.",
		ConstLabels: constantLabels,
	}, trackLabels)

	m.tracksDeactivated = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "tracks_deactivated_total",
		Help:        "Number of times a source track stopped being active: a mute or silence was detected, it was removed, or the egress ended.",
		ConstLabels: constantLabels,
	}, trackLabels)

	m.timeToFirstOutput = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "time_to_first_output_seconds",
		Help:        "Seconds from the request to a destination's first output: media accepted by a stream or websocket, or a segment or image on primary storage. File outputs and destinations that never deliver are not observed.",
		Buckets:     []float64{0.25, 0.5, 1, 2, 3, 5, 7.5, 10, 15, 20, 30, 45, 60},
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.firstOutputTimeouts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   promNamespace,
		Subsystem:   promSubsystem,
		Name:        "first_output_timeout_total",
		Help:        "Number of destinations still without a first output well after the egress became active; each destination is counted once.",
		ConstLabels: constantLabels,
	}, destinationLabels)

	m.uploadsCounter = registerCollector(reg, m.uploadsCounter)
	m.uploadsResponseTime = registerCollector(reg, m.uploadsResponseTime)
	m.backupCounter = registerCollector(reg, m.backupCounter)
	m.timeToActive = registerCollector(reg, m.timeToActive)
	m.finalizationDuration = registerCollector(reg, m.finalizationDuration)
	m.streamReconnects = registerCollector(reg, m.streamReconnects)
	m.destinationsAttached = registerCollector(reg, m.destinationsAttached)
	m.destinationsDetached = registerCollector(reg, m.destinationsDetached)
	m.productionStalls = registerCollector(reg, m.productionStalls)
	m.productionStallEnds = registerCollector(reg, m.productionStallEnds)
	m.productionStallTime = registerCollector(reg, m.productionStallTime)
	m.deliveryStalls = registerCollector(reg, m.deliveryStalls)
	m.deliveryStallEnds = registerCollector(reg, m.deliveryStallEnds)
	m.deliveryStallTime = registerCollector(reg, m.deliveryStallTime)
	m.streamDowntime = registerCollector(reg, m.streamDowntime)
	m.droppedMedia = registerCollector(reg, m.droppedMedia)
	m.tracksActivated = registerCollector(reg, m.tracksActivated)
	m.tracksDeactivated = registerCollector(reg, m.tracksDeactivated)
	m.timeToFirstOutput = registerCollector(reg, m.timeToFirstOutput)
	m.firstOutputTimeouts = registerCollector(reg, m.firstOutputTimeouts)

	return m
}

func (m *HandlerMonitor) IncUploadCountSuccess(uploadType string, hasCustomEndpoint bool, elapsed float64) {
	labels := prometheus.Labels{labelType: uploadType, labelStatus: "success", labelCustomEndpoint: strconv.FormatBool(hasCustomEndpoint)}
	m.uploadsCounter.With(labels).Add(1)
	m.uploadsResponseTime.With(labels).Observe(elapsed)
}

func (m *HandlerMonitor) IncUploadCountFailure(uploadType string, status string, hasCustomEndpoint bool, elapsed float64) {
	labels := prometheus.Labels{labelType: uploadType, labelStatus: status, labelCustomEndpoint: strconv.FormatBool(hasCustomEndpoint)}
	m.uploadsCounter.With(labels).Add(1)
	m.uploadsResponseTime.With(labels).Observe(elapsed)
}

func (m *HandlerMonitor) IncBackupStorageWrites(outputType string) {
	m.backupCounter.With(prometheus.Labels{"output_type": outputType}).Add(1)
}

func (m *HandlerMonitor) ObserveTimeToActive(requestType, outputs string, elapsed time.Duration) {
	m.timeToActive.With(prometheus.Labels{labelType: requestType, labelOutputs: outputs}).Observe(elapsed.Seconds())
}

func (m *HandlerMonitor) ObserveFinalization(requestType, outputs string, elapsed time.Duration) {
	m.finalizationDuration.With(prometheus.Labels{labelType: requestType, labelOutputs: outputs}).Observe(elapsed.Seconds())
}

func (m *HandlerMonitor) IncStreamReconnects(requestType string) {
	m.streamReconnects.With(prometheus.Labels{labelType: requestType}).Inc()
}

func (m *HandlerMonitor) DestinationAttached(requestType, outputKind string) {
	m.destinationsAttached.With(prometheus.Labels{labelType: requestType, labelOutputKind: outputKind}).Inc()
}

func (m *HandlerMonitor) DestinationDetached(requestType, outputKind string) {
	m.destinationsDetached.With(prometheus.Labels{labelType: requestType, labelOutputKind: outputKind}).Inc()
}

func (m *HandlerMonitor) ProductionStallStarted(requestType, outputKind string) {
	m.productionStalls.With(prometheus.Labels{labelType: requestType, labelOutputKind: outputKind}).Inc()
}

func (m *HandlerMonitor) ProductionStallEnded(requestType, outputKind string, stalledFor time.Duration) {
	labels := prometheus.Labels{labelType: requestType, labelOutputKind: outputKind}
	m.productionStallEnds.With(labels).Inc()
	m.productionStallTime.With(labels).Observe(stalledFor.Seconds())
}

func (m *HandlerMonitor) DeliveryStallStarted(requestType, outputKind string) {
	m.deliveryStalls.With(prometheus.Labels{labelType: requestType, labelOutputKind: outputKind}).Inc()
}

func (m *HandlerMonitor) DeliveryStallEnded(requestType, outputKind string, stalledFor time.Duration) {
	labels := prometheus.Labels{labelType: requestType, labelOutputKind: outputKind}
	m.deliveryStallEnds.With(labels).Inc()
	m.deliveryStallTime.With(labels).Observe(stalledFor.Seconds())
}

func (m *HandlerMonitor) DeliveryDowntime(requestType, outputKind string, downtime time.Duration) {
	labels := prometheus.Labels{labelType: requestType, labelOutputKind: outputKind}
	m.streamDowntime.With(labels).Add(downtime.Seconds())
}

func (m *HandlerMonitor) DroppedMedia(requestType, mediaKind, point, outputKind string, dropped time.Duration) {
	m.droppedMedia.With(prometheus.Labels{
		labelType:       requestType,
		labelMediaKind:  mediaKind,
		labelPoint:      point,
		labelOutputKind: outputKind,
	}).Add(dropped.Seconds())
}

func (m *HandlerMonitor) TrackActivated(requestType, mediaKind string) {
	m.tracksActivated.With(prometheus.Labels{labelType: requestType, labelMediaKind: mediaKind}).Inc()
}

func (m *HandlerMonitor) TrackDeactivated(requestType, mediaKind string) {
	m.tracksDeactivated.With(prometheus.Labels{labelType: requestType, labelMediaKind: mediaKind}).Inc()
}

func (m *HandlerMonitor) ObserveTimeToFirstOutput(requestType, outputKind string, elapsed time.Duration) {
	m.timeToFirstOutput.With(prometheus.Labels{labelType: requestType, labelOutputKind: outputKind}).Observe(elapsed.Seconds())
}

func (m *HandlerMonitor) IncFirstOutputTimeouts(requestType, outputKind string) {
	m.firstOutputTimeouts.With(prometheus.Labels{labelType: requestType, labelOutputKind: outputKind}).Inc()
}

func (m *HandlerMonitor) RegisterSegmentsChannelSizeGauge(nodeID, clusterID, egressID string, channelSizeFunction func() float64) {
	segmentsUploadsGauge := prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace:   promNamespace,
			Subsystem:   promSubsystem,
			Name:        "segments_uploads_channel_size",
			Help:        "number of segment uploads pending in channel",
			ConstLabels: prometheus.Labels{labelNodeID: nodeID, labelClusterID: clusterID, "egress_id": egressID},
		}, channelSizeFunction)
	prometheus.MustRegister(segmentsUploadsGauge)
}

func (m *HandlerMonitor) RegisterPlaylistChannelSizeGauge(nodeID, clusterID, egressID string, channelSizeFunction func() float64) {
	playlistUploadsGauge := prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace:   promNamespace,
			Subsystem:   promSubsystem,
			Name:        "playlist_uploads_channel_size",
			Help:        "number of playlist updates pending in channel",
			ConstLabels: prometheus.Labels{labelNodeID: nodeID, labelClusterID: clusterID, "egress_id": egressID},
		}, channelSizeFunction)
	prometheus.MustRegister(playlistUploadsGauge)
}

func registerCollector[T prometheus.Collector](reg prometheus.Registerer, c T) T {
	if err := reg.Register(c); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(T); ok {
				return existing
			}
		}
		panic(err)
	}
	return c
}
