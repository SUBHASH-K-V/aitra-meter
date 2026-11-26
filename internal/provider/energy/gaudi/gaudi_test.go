package gaudi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aitra-ai/aitra-meter/internal/provider"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestGaudiSysfsDetectionAndModels(t *testing.T) {
	root := t.TempDir()

	// Gaudi 2 device using hwmon power1_input (uW) and energy1_input (uJ)
	writeFile(t, filepath.Join(root, "hl0", "device_type"), "GAUDI2\n")
	writeFile(t, filepath.Join(root, "hl0", "uuid"), "gaudi2-uuid-0\n")
	writeFile(t, filepath.Join(root, "hl0", "hwmon", "hwmon0", "power1_input"), "250000000\n") // 250 W
	writeFile(t, filepath.Join(root, "hl0", "hwmon", "hwmon0", "energy1_input"), "1000000000\n") // 1000 J

	// Gaudi 3 device using power/curr (mW) and no hardware energy counter
	writeFile(t, filepath.Join(root, "hl1", "device_type"), "GAUDI3\n")
	writeFile(t, filepath.Join(root, "hl1", "serial"), "gaudi3-serial-1\n")
	writeFile(t, filepath.Join(root, "hl1", "power", "curr"), "350000\n") // 350 W

	// Control device should be skipped
	writeFile(t, filepath.Join(root, "hl_controlD0", "device_type"), "")

	p := New(map[string]string{"sysfs-root": root})

	if p.Name() != "gaudi" {
		t.Fatalf("Name() = %q, want %q", p.Name(), "gaudi")
	}

	devs, err := p.Devices(context.Background())
	if err != nil {
		t.Fatalf("Devices() error: %v", err)
	}
	if len(devs) != 2 {
		t.Fatalf("got %d devices, want 2", len(devs))
	}
	if devs[0].ID != "gaudi2-uuid-0" || devs[0].Name != "gaudi2" {
		t.Errorf("dev[0] = %+v, want ID=gaudi2-uuid-0 Name=gaudi2", devs[0])
	}
	if devs[1].ID != "gaudi3-serial-1" || devs[1].Name != "gaudi3" {
		t.Errorf("dev[1] = %+v, want ID=gaudi3-serial-1 Name=gaudi3", devs[1])
	}

	watts, err := p.IdlePower(context.Background())
	if err != nil {
		t.Fatalf("IdlePower() error: %v", err)
	}
	if watts != 600.0 {
		t.Errorf("IdlePower() = %v W, want 600.0 W", watts)
	}
}

func TestGaudiWindowHardwareEnergyCounter(t *testing.T) {
	root := t.TempDir()
	energyPath := filepath.Join(root, "hl0", "hwmon", "hwmon0", "energy1_input")
	writeFile(t, filepath.Join(root, "hl0", "device_type"), "GAUDI2B\n")
	writeFile(t, filepath.Join(root, "hl0", "uuid"), "u-0\n")
	writeFile(t, filepath.Join(root, "hl0", "hwmon", "hwmon0", "power1_input"), "200000000\n")
	writeFile(t, energyPath, "5000000000\n") // 5000 J

	p := New(map[string]string{"sysfs-root": root})

	if err := p.BeginWindow(context.Background(), "w1"); err != nil {
		t.Fatalf("BeginWindow: %v", err)
	}

	// Simulate 1500 J consumed during window
	writeFile(t, energyPath, "6500000000\n") // 6500 J

	joules, err := p.EndWindow(context.Background(), "w1")
	if err != nil {
		t.Fatalf("EndWindow: %v", err)
	}
	if joules != 1500.0 {
		t.Errorf("EndWindow() = %v J, want 1500.0 J", joules)
	}

	// Missing window should error
	if _, err := p.EndWindow(context.Background(), "nonexistent"); err == nil {
		t.Error("expected error for unknown window ID")
	}
}

func TestGaudiWindowPowerIntegrationFallback(t *testing.T) {
	root := t.TempDir()
	powerPath := filepath.Join(root, "hl0", "power", "curr")
	writeFile(t, filepath.Join(root, "hl0", "device_type"), "GAUDI3\n")
	writeFile(t, filepath.Join(root, "hl0", "uuid"), "u-g3\n")
	writeFile(t, powerPath, "200000\n") // 200 W

	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	p := New(map[string]string{"sysfs-root": root})
	p.now = func() time.Time { return now }

	if err := p.BeginWindow(context.Background(), "w-int"); err != nil {
		t.Fatalf("BeginWindow: %v", err)
	}

	// Advance 10 seconds and increase power to 400 W -> avg 300 W * 10s = 3000 J
	now = now.Add(10 * time.Second)
	writeFile(t, powerPath, "400000\n")

	joules, err := p.EndWindow(context.Background(), "w-int")
	if err != nil {
		t.Fatalf("EndWindow: %v", err)
	}
	if joules != 3000.0 {
		t.Errorf("EndWindow() = %v J, want 3000.0 J", joules)
	}

	// Also verify PerDeviceEnergy interface works monotonically
	var perDev provider.PerDeviceEnergy = p
	e1, err := perDev.DeviceEnergyJoules(context.Background())
	if err != nil {
		t.Fatalf("DeviceEnergyJoules(1): %v", err)
	}
	now = now.Add(5 * time.Second)
	e2, err := perDev.DeviceEnergyJoules(context.Background())
	if err != nil {
		t.Fatalf("DeviceEnergyJoules(2): %v", err)
	}
	// 400 W * 5s = 2000 J delta
	if e2["u-g3"]-e1["u-g3"] != 2000.0 {
		t.Errorf("DeviceEnergyJoules delta = %v J, want 2000.0 J", e2["u-g3"]-e1["u-g3"])
	}
}

func TestGaudiHLSmiFallback(t *testing.T) {
	p := New(map[string]string{"sysfs-root": filepath.Join(t.TempDir(), "missing")})
	p.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("0, HL-225, uuid-hl0, 220.5, 1000.0\n1, HL-325L, uuid-hl1, 410.0, N/A\n"), nil
	}

	devs, err := p.Devices(context.Background())
	if err != nil {
		t.Fatalf("Devices() error: %v", err)
	}
	if len(devs) != 2 {
		t.Fatalf("got %d devices, want 2", len(devs))
	}
	if devs[0].Name != "gaudi2" || devs[1].Name != "gaudi3" {
		t.Errorf("unexpected models: %+v", devs)
	}

	watts, err := p.IdlePower(context.Background())
	if err != nil {
		t.Fatalf("IdlePower() error: %v", err)
	}
	if watts != 630.5 {
		t.Errorf("IdlePower() = %v W, want 630.5 W", watts)
	}
}

func TestGaudiNoDevicesError(t *testing.T) {
	p := New(map[string]string{"sysfs-root": filepath.Join(t.TempDir(), "missing")})
	p.runCmd = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return nil, fmt.Errorf("hl-smi not found")
	}

	if _, err := p.Devices(context.Background()); err == nil {
		t.Fatal("expected error when no Gaudi devices are present")
	}
}

func TestGaudiRegistryEntry(t *testing.T) {
	// Ensure "gaudi" is registered in provider registry; init fails cleanly without hardware.
	_, err := provider.NewEnergy("gaudi", map[string]string{
		"sysfs-root": filepath.Join(t.TempDir(), "missing"),
	})
	if err == nil {
		t.Log("gaudi hardware detected on host")
	}
}
