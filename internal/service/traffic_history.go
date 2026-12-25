package service

import (
	"context"
	"slices"
	"sync"
	"time"

	"rosboard/internal/model"
)

const (
	trafficHistoryLimit = 360
	// Samples are stamped when a poll starts and stored when it ends, so a
	// bucket only becomes final once no running poll can still write into it.
	trafficBucketSettle = time.Minute
)

// trafficHistory keeps the finished buckets of each chart resolution. They
// never change again, so a poll only has to read the samples behind them.
type trafficHistory struct {
	mu      sync.Mutex
	entries map[time.Duration]trafficHistoryEntry
}

type trafficHistoryEntry struct {
	interfaces []string
	from, to   time.Time // finished buckets cover [from, to)
	finished   []model.RateSample
}

// TrafficHistory returns the combined rate of the selected traffic interfaces
// over the window that ends at now, averaged per bucket.
func (m *Monitor) TrafficHistory(ctx context.Context, now time.Time, window, bucket time.Duration) ([]model.RateSample, error) {
	m.mu.RLock()
	interfaces := m.trafficScope.selectedNames()
	m.mu.RUnlock()
	if bucket <= time.Second {
		samples, err := m.store.LoadInterfaceSamples(ctx, interfaces, now.Add(-window))
		return latestRateSamples(samples, trafficHistoryLimit), err
	}

	m.trafficHistory.mu.Lock()
	defer m.trafficHistory.mu.Unlock()
	from := now.Add(-window).Truncate(bucket)
	settled := now.Add(-trafficBucketSettle).Truncate(bucket)
	entry := m.trafficHistory.entries[bucket]
	if !slices.Equal(entry.interfaces, interfaces) || from.Before(entry.from) || from.After(entry.to) || settled.Before(entry.to) {
		entry = trafficHistoryEntry{interfaces: interfaces, to: from}
	}
	samples, err := m.store.LoadInterfaceSamples(ctx, interfaces, entry.to)
	if err != nil {
		return nil, err
	}
	expired := 0
	for expired < len(entry.finished) && entry.finished[expired].Timestamp.Before(from) {
		expired++
	}
	buckets := append(slices.Clone(entry.finished[expired:]), downsampleRateSamples(samples, bucket)...)

	finished := len(buckets)
	for finished > 0 && !buckets[finished-1].Timestamp.Before(settled) {
		finished--
	}
	if m.trafficHistory.entries == nil {
		m.trafficHistory.entries = map[time.Duration]trafficHistoryEntry{}
	}
	m.trafficHistory.entries[bucket] = trafficHistoryEntry{interfaces: interfaces, from: from, to: settled, finished: buckets[:finished:finished]}
	return latestRateSamples(buckets, trafficHistoryLimit), nil
}

func downsampleRateSamples(samples []model.RateSample, bucket time.Duration) []model.RateSample {
	result := make([]model.RateSample, 0, min(len(samples), trafficHistoryLimit+1))
	count := 0
	average := func() {
		if count > 0 {
			result[len(result)-1].UploadBps /= float64(count)
			result[len(result)-1].DownloadBps /= float64(count)
		}
	}
	for _, sample := range samples {
		at := sample.Timestamp.Truncate(bucket)
		if len(result) == 0 || !result[len(result)-1].Timestamp.Equal(at) {
			average()
			result = append(result, model.RateSample{Timestamp: at})
			count = 0
		}
		current := &result[len(result)-1]
		current.UploadBps += sample.UploadBps
		current.DownloadBps += sample.DownloadBps
		count++
	}
	average()
	return result
}

func latestRateSamples(samples []model.RateSample, limit int) []model.RateSample {
	if len(samples) <= limit {
		return samples
	}
	return samples[len(samples)-limit:]
}
