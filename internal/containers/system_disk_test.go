package containers

import (
	"context"
	"testing"

	"rosboard/internal/config"
	"rosboard/internal/routeros"
)

func TestSystemStorageFallbackOnlyWithoutDataDisk(t *testing.T) {
	emptySlots := []routeros.RouterOSObject{
		{"slot": "log", "empty": "true", "mounted": "false", "fs": "-"},
		{"slot": "sata1", "empty": "true", "mounted": "false", "fs": "-"},
	}
	resource := []routeros.RouterOSObject{{"architecture-name": "x86_64", "free-hdd-space": "6265221120"}}
	read := func(disks []routeros.RouterOSObject) []Disk {
		s := NewService()
		s.ReaderFor = func(config.DeviceConfig) Reader {
			return fakeReader{data: map[routeros.ContainerMenu][]routeros.RouterOSObject{
				routeros.ContainerList: {}, routeros.ContainerDisk: disks, routeros.ContainerResource: resource,
			}}
		}
		snap, err := s.readSnapshot(context.Background(), config.DeviceConfig{ID: "d", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return snap.Options.Disks
	}

	disks := read(emptySlots)
	last := disks[len(disks)-1]
	if len(disks) != 3 || last != (Disk{Name: SystemDiskName, FreeBytes: 6265221120, Writable: true, System: true}) {
		t.Fatalf("expected system storage fallback, got %+v", disks)
	}
	for _, d := range read([]routeros.RouterOSObject{{"slot": "sata1", "fs": "ext4", "free": "4 GiB"}}) {
		if d.System {
			t.Fatalf("system storage must not be offered beside a data disk: %+v", d)
		}
	}
}

func TestStoragePath(t *testing.T) {
	if got := storagePath("sata1", "images", "a.tar"); got != "/sata1/rosboard/images/a.tar" {
		t.Fatal(got)
	}
	if got := storagePath(SystemDiskName, "images", "a.tar"); got != "/rosboard/images/a.tar" {
		t.Fatal(got)
	}
	if got := storagePath(SystemDiskName, "containers", "app", "rootfs"); !writableDirectory(got, []Disk{{Name: SystemDiskName, Writable: true, System: true}}) {
		t.Fatalf("%s should be writable on system storage", got)
	}
}
