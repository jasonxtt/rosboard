package service

import (
	"context"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"rosboard/internal/model"
	"rosboard/internal/store"
)

func TestTrafficHistoryCacheMatchesFreshRead(t *testing.T) {
	storage := openBenchStore(t)
	ctx := context.Background()
	random := rand.New(rand.NewPCG(5, 6))
	scope := func(names ...string) trafficScope {
		var result trafficScope
		for _, name := range names {
			result.Interfaces = append(result.Interfaces, TrafficInterface{Name: name})
		}
		return result
	}
	cached := &Monitor{store: storage, trafficScope: scope("wan1", "wan2")}
	now := time.Unix(1_700_000_000, 0).UTC()
	for step := range 600 {
		// Mostly live polling, sometimes a gap longer than the whole window.
		switch {
		case step%200 == 199:
			now = now.Add(3 * time.Hour)
		case step%50 == 49:
			now = now.Add(time.Duration(random.IntN(20)) * time.Minute)
		default:
			now = now.Add(time.Duration(1+random.IntN(12)) * time.Second)
		}
		if step == 300 {
			cached.trafficScope = scope("wan2")
		}
		if step == 450 {
			now = now.Add(-10 * time.Minute) // clock correction
		}
		// The sample is stamped before it is stored, like a slow poll does.
		sampledAt := now.Add(-time.Duration(random.IntN(15)) * time.Second)
		if err := storage.SaveInterfaceSamples(ctx, sampledAt, []store.InterfaceSample{
			{Name: "wan1", UploadBps: float64(random.IntN(1000)), DownloadBps: float64(random.IntN(1000))},
			{Name: "wan2", UploadBps: float64(random.IntN(1000)), DownloadBps: float64(random.IntN(1000))},
			{Name: "lan", UploadBps: 1e9, DownloadBps: 1e9},
		}); err != nil {
			t.Fatal(err)
		}
		fresh := &Monitor{store: storage, trafficScope: cached.trafficScope}
		for _, bucket := range []time.Duration{10 * time.Second, time.Minute} {
			want, err := fresh.TrafficHistory(ctx, now, time.Hour, bucket)
			if err != nil {
				t.Fatal(err)
			}
			got, err := cached.TrafficHistory(ctx, now, time.Hour, bucket)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) == 0 || !reflect.DeepEqual(got, want) {
				t.Fatalf("step %d bucket %s: cached history differs\n got %v\nwant %v", step, bucket, got, want)
			}
		}
	}
}

func TestTrafficHistoryKeepsNewestBuckets(t *testing.T) {
	storage := openBenchStore(t)
	end := time.Unix(1_700_000_000, 0).UTC().Truncate(time.Minute)
	for index := range 361 {
		if err := storage.SaveInterfaceSamples(context.Background(), end.Add(time.Duration(index-360)*time.Minute), []store.InterfaceSample{{Name: "wan1", UploadBps: float64(index)}}); err != nil {
			t.Fatal(err)
		}
	}
	monitor := &Monitor{store: storage, trafficScope: trafficScope{Interfaces: []TrafficInterface{{Name: "wan1"}}}}
	var got []model.RateSample
	for range 2 {
		var err error
		if got, err = monitor.TrafficHistory(context.Background(), end, 6*time.Hour, time.Minute); err != nil {
			t.Fatal(err)
		}
		if len(got) != 360 || got[0].UploadBps != 1 || got[359].UploadBps != 360 {
			t.Fatalf("unexpected retained buckets: %d, first %#v, last %#v", len(got), got[0], got[len(got)-1])
		}
	}
}
