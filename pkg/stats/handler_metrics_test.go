package stats

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

// A linked library that registers a labelless gauge on the default registry
// must not reach the service-side merge; only livekit_egress_ families leave
// the handler.
func TestFilterHandlerFamilies_DropsForeignFamilies(t *testing.T) {
	reg := prometheus.NewRegistry()
	egressGauge := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "livekit", Subsystem: "egress", Name: "test_queue_depth",
	})
	foreignGauge := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "cloud", Subsystem: "changepub", Name: "tx_buffers_in_flight",
	})
	foreignCounter := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "go_sql_wait_count_total",
	}, []string{"db_name"})
	reg.MustRegister(egressGauge, foreignGauge, foreignCounter)
	egressGauge.Set(3)
	foreignGauge.Set(1)
	foreignCounter.WithLabelValues("project").Inc()

	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 3)

	kept := FilterHandlerFamilies(families)
	require.Len(t, kept, 1)
	require.Equal(t, "livekit_egress_test_queue_depth", kept[0].GetName())
	require.Equal(t, 3.0, kept[0].Metric[0].Gauge.GetValue())
}

// The finalization histogram and the reconnect counter carry the
// livekit_egress_ prefix and promlint names, so they survive the handler
// export filter and reach the service-side merge with their labels intact.
func TestHandlerMonitor_ExportsFinalizationAndReconnects(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newHandlerMonitor("node", "cluster", reg)

	m.ObserveFinalization("room_composite", "file+stream", 12*time.Second)
	m.IncStreamReconnects("room_composite")
	m.IncStreamReconnects("room_composite")

	families, err := reg.Gather()
	require.NoError(t, err)
	kept := FilterHandlerFamilies(families)

	byName := map[string]*dto.MetricFamily{}
	for _, f := range kept {
		byName[f.GetName()] = f
	}

	hist, ok := byName["livekit_egress_finalization_seconds"]
	require.True(t, ok, "finalization histogram must be exported")
	require.Len(t, hist.Metric, 1)
	require.Equal(t, uint64(1), hist.Metric[0].Histogram.GetSampleCount())
	require.Equal(t, 12.0, hist.Metric[0].Histogram.GetSampleSum())
	require.Equal(t, map[string]string{
		"node_id": "node", "cluster_id": "cluster",
		"type": "room_composite", "outputs": "file+stream",
	}, labelMap(hist.Metric[0]))

	counter, ok := byName["livekit_egress_stream_reconnects_total"]
	require.True(t, ok, "reconnect counter must be exported")
	require.Len(t, counter.Metric, 1)
	require.Equal(t, 2.0, counter.Metric[0].Counter.GetValue())
	require.Equal(t, map[string]string{
		"node_id": "node", "cluster_id": "cluster", "type": "room_composite",
	}, labelMap(counter.Metric[0]))
}

// The watchdog's counter pairs and duration histogram carry only type and
// output_kind, so same-labeled series from different handlers add in the
// service merge and no per-egress series is created.
func TestHandlerMonitor_ExportsProductionWatchdog(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newHandlerMonitor("node", "cluster", reg)

	m.DestinationAttached("room_composite", "stream")
	m.DestinationAttached("room_composite", "stream")
	m.DestinationDetached("room_composite", "stream")
	m.ProductionStallStarted("room_composite", "stream")
	m.ProductionStallEnded("room_composite", "stream", 42*time.Second)

	families, err := reg.Gather()
	require.NoError(t, err)
	byName := map[string]*dto.MetricFamily{}
	for _, f := range FilterHandlerFamilies(families) {
		byName[f.GetName()] = f
	}
	labels := map[string]string{
		"node_id": "node", "cluster_id": "cluster", "type": "room_composite", "output_kind": "stream",
	}

	for name, want := range map[string]float64{
		"livekit_egress_destinations_attached_total": 2,
		"livekit_egress_destinations_detached_total": 1,
		"livekit_egress_production_stalls_total":     1,
		"livekit_egress_production_stall_ends_total": 1,
	} {
		f, ok := byName[name]
		require.True(t, ok, name)
		require.Len(t, f.Metric, 1)
		require.Equal(t, want, f.Metric[0].Counter.GetValue(), name)
		require.Equal(t, labels, labelMap(f.Metric[0]), name)
	}

	hist, ok := byName["livekit_egress_production_stall_seconds"]
	require.True(t, ok)
	require.Len(t, hist.Metric, 1)
	require.Equal(t, uint64(1), hist.Metric[0].Histogram.GetSampleCount())
	require.Equal(t, 42.0, hist.Metric[0].Histogram.GetSampleSum())
	require.Equal(t, labels, labelMap(hist.Metric[0]))
}

// The delivery stall pair, histogram and downtime carry type and output_kind
// like the production ones, so stream and segment downtime stay apart.
func TestHandlerCounterPairs_NameExportedCounters(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newHandlerMonitor("node", "cluster", reg)

	m.DestinationAttached("track", "file")
	m.DestinationDetached("track", "file")
	m.ProductionStallStarted("track", "file")
	m.ProductionStallEnded("track", "file", time.Second)
	m.DeliveryStallStarted("track", "file")
	m.DeliveryStallEnded("track", "file", time.Second)
	m.TrackActivated("track", "audio")
	m.TrackDeactivated("track", "audio")

	families, err := reg.Gather()
	require.NoError(t, err)
	labels := map[string]map[string]string{}
	for _, f := range families {
		if f.GetType() == dto.MetricType_COUNTER {
			labels[f.GetName()] = labelMap(f.Metric[0])
		}
	}
	for _, pair := range HandlerCounterPairs {
		require.Contains(t, labels, pair.Starts)
		require.Contains(t, labels, pair.Ends)
		require.Equal(t, labels[pair.Starts], labels[pair.Ends])
	}
}

func TestHandlerMonitor_ExportsDeliveryWatchdog(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newHandlerMonitor("node", "cluster", reg)

	m.DeliveryStallStarted("room_composite", "stream")
	m.DeliveryStallStarted("room_composite", "stream")
	m.DeliveryStallEnded("room_composite", "stream", 12*time.Second)
	m.DeliveryDowntime("room_composite", "stream", 2*time.Second)
	m.DeliveryDowntime("room_composite", "stream", 2500*time.Millisecond)
	m.DeliveryDowntime("room_composite", "segments", 4*time.Second)

	families, err := reg.Gather()
	require.NoError(t, err)
	byName := map[string]*dto.MetricFamily{}
	for _, f := range FilterHandlerFamilies(families) {
		byName[f.GetName()] = f
	}
	labels := map[string]string{
		"node_id": "node", "cluster_id": "cluster", "type": "room_composite", "output_kind": "stream",
	}

	for name, want := range map[string]float64{
		"livekit_egress_delivery_stalls_total":     2,
		"livekit_egress_delivery_stall_ends_total": 1,
	} {
		f, ok := byName[name]
		require.True(t, ok, name)
		require.Len(t, f.Metric, 1)
		require.Equal(t, want, f.Metric[0].Counter.GetValue(), name)
		require.Equal(t, labels, labelMap(f.Metric[0]), name)
	}

	hist, ok := byName["livekit_egress_delivery_stall_seconds"]
	require.True(t, ok)
	require.Len(t, hist.Metric, 1)
	require.Equal(t, uint64(1), hist.Metric[0].Histogram.GetSampleCount())
	require.Equal(t, 12.0, hist.Metric[0].Histogram.GetSampleSum())
	require.Equal(t, labels, labelMap(hist.Metric[0]))

	downtime, ok := byName["livekit_egress_stream_downtime_seconds_total"]
	require.True(t, ok)
	byKind := map[string]float64{}
	for _, metric := range downtime.Metric {
		got := labelMap(metric)
		byKind[got["output_kind"]] = metric.Counter.GetValue()
		got["output_kind"] = "stream"
		require.Equal(t, labels, got)
	}
	require.Equal(t, map[string]float64{"stream": 4.5, "segments": 4}, byKind)
}

func TestHandlerMonitor_ExportsDroppedMedia(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newHandlerMonitor("node", "cluster", reg)

	m.DroppedMedia("room_composite", "video", "track_queue", "", 2*time.Second)
	m.DroppedMedia("room_composite", "video", "track_queue", "", 500*time.Millisecond)
	m.DroppedMedia("room_composite", "muxed", "output", "stream", 4*time.Second)

	families, err := reg.Gather()
	require.NoError(t, err)
	var dropped *dto.MetricFamily
	for _, f := range FilterHandlerFamilies(families) {
		if f.GetName() == "livekit_egress_dropped_media_seconds_total" {
			dropped = f
		}
	}
	require.NotNil(t, dropped)

	byPoint := map[string]float64{}
	for _, metric := range dropped.Metric {
		labels := labelMap(metric)
		require.Equal(t, "room_composite", labels["type"])
		byPoint[labels["media_kind"]+"/"+labels["point"]+"/"+labels["output_kind"]] = metric.Counter.GetValue()
	}
	require.Equal(t, map[string]float64{"video/track_queue/": 2.5, "muxed/output/stream": 4}, byPoint)
}

// The first output histogram and the timeout counter carry type and output_kind. Every kind shares one bucket
// layout, which resolves a stream's sub-second start and a segment output's first upload alike.
func TestHandlerMonitor_ExportsFirstOutput(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newHandlerMonitor("node", "cluster", reg)

	m.ObserveTimeToFirstOutput("room_composite", "stream", 800*time.Millisecond)
	m.ObserveTimeToFirstOutput("room_composite", "segments", 9*time.Second)
	m.IncFirstOutputTimeouts("room_composite", "stream")

	families, err := reg.Gather()
	require.NoError(t, err)
	byName := map[string]*dto.MetricFamily{}
	for _, f := range FilterHandlerFamilies(families) {
		byName[f.GetName()] = f
	}
	labels := func(kind string) map[string]string {
		return map[string]string{"node_id": "node", "cluster_id": "cluster", "type": "room_composite", "output_kind": kind}
	}

	hist, ok := byName["livekit_egress_time_to_first_output_seconds"]
	require.True(t, ok)
	require.Len(t, hist.Metric, 2)
	// the bucket an observation first falls in, by output kind
	firstBucket := map[string]float64{}
	for _, metric := range hist.Metric {
		kind := labelMap(metric)["output_kind"]
		require.Equal(t, labels(kind), labelMap(metric))
		require.Equal(t, uint64(1), metric.Histogram.GetSampleCount())

		var bounds []float64
		for _, bucket := range metric.Histogram.Bucket {
			bounds = append(bounds, bucket.GetUpperBound())
			if _, found := firstBucket[kind]; !found && bucket.GetCumulativeCount() == 1 {
				firstBucket[kind] = bucket.GetUpperBound()
			}
		}
		require.Equal(t, []float64{0.25, 0.5, 1, 2, 3, 5, 7.5, 10, 15, 20, 30, 45, 60}, bounds)
	}
	require.Equal(t, map[string]float64{"stream": 1, "segments": 10}, firstBucket)

	timeouts, ok := byName["livekit_egress_first_output_timeout_total"]
	require.True(t, ok)
	require.Len(t, timeouts.Metric, 1)
	require.Equal(t, 1.0, timeouts.Metric[0].Counter.GetValue())
	require.Equal(t, labels("stream"), labelMap(timeouts.Metric[0]))
}

func TestNewHandlerMonitor_ReusesExistingCollectors(t *testing.T) {
	reg := prometheus.NewRegistry()
	m1 := newHandlerMonitor("node", "cluster", reg)
	m2 := newHandlerMonitor("node", "cluster", reg)

	m1.IncStreamReconnects("room_composite")
	m2.IncStreamReconnects("room_composite")

	families, err := reg.Gather()
	require.NoError(t, err)

	var found float64
	for _, f := range families {
		if f.GetName() == "livekit_egress_stream_reconnects_total" {
			require.Len(t, f.Metric, 1)
			found = f.Metric[0].Counter.GetValue()
		}
	}
	require.Equal(t, 2.0, found)
}

func labelMap(m *dto.Metric) map[string]string {
	out := make(map[string]string, len(m.Label))
	for _, l := range m.Label {
		out[l.GetName()] = l.GetValue()
	}
	return out
}
