// Package gaudi provides an EnergyProvider for Intel Gaudi 2 and Gaudi 3
// accelerators.
//
// It auto-detects Gaudi devices on the host node using the Habana Labs Linux
// driver sysfs tree (/sys/class/habanalabs/hl* or /sys/class/accel/accel*)
// and falls back to the hl-smi CLI when sysfs power/energy files are absent.
//
// When hardware cumulative energy counters are not exposed by the driver,
// GaudiProvider integrates instantaneous power draw over elapsed window time
// (trapezoidal rule) so BeginWindow/EndWindow and DeviceEnergyJoules always
// return monotonic Joules.
//
// Config keys (energyProvider.config in values.yaml):
//
//	sysfs-root   override sysfs directory (default /sys/class/habanalabs)
//	hl-smi-path  override hl-smi binary path (default hl-smi)
package gaudi

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aitra-ai/aitra-meter/internal/provider"
)

const (
	defaultSysfsRoot = "/sys/class/habanalabs"
	accelSysfsRoot   = "/sys/class/accel"
	defaultHLSmiPath = "hl-smi"
)

func init() {
	provider.RegisterEnergy("gaudi", func(config map[string]string) (provider.EnergyProvider, error) {
		p := New(config)
		if _, err := p.detectDevices(context.Background()); err != nil {
			return nil, fmt.Errorf("gaudi init: %w", err)
		}
		return p, nil
	})
}

type cmdRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

type deviceReading struct {
	id         string
	model      string // "gaudi2" or "gaudi3"
	powerWatts float64
	energyJ    float64
	hasEnergy  bool
}

type windowSnapshot struct {
	startTime     time.Time
	startEnergyJ  float64
	startPowerW   float64
	hasHWEnergy   bool
}

type softEnergyState struct {
	lastTime   time.Time
	lastPowerW float64
	totalJ     float64
}

// GaudiProvider implements provider.EnergyProvider and provider.PerDeviceEnergy
// for Intel Gaudi 2 and Gaudi 3 accelerators.
type GaudiProvider struct {
	sysfsRoot string
	hlSmiPath string
	runCmd    cmdRunner
	now       func() time.Time

	mu          sync.Mutex
	windows     map[string]*windowSnapshot
	softEnergy  map[string]*softEnergyState
	idleWatts   float64
}

// New creates a GaudiProvider from a config map. Unset keys use defaults.
func New(config map[string]string) *GaudiProvider {
	sysfsRoot := config["sysfs-root"]
	if sysfsRoot == "" {
		sysfsRoot = defaultSysfsRoot
	}
	hlSmiPath := config["hl-smi-path"]
	if hlSmiPath == "" {
		hlSmiPath = defaultHLSmiPath
	}
	return &GaudiProvider{
		sysfsRoot: sysfsRoot,
		hlSmiPath: hlSmiPath,
		runCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		},
		now:        time.Now,
		windows:    make(map[string]*windowSnapshot),
		softEnergy: make(map[string]*softEnergyState),
	}
}

// Name returns the provider identifier used in metric labels and logs.
func (g *GaudiProvider) Name() string { return "gaudi" }

// Devices enumerates Intel Gaudi accelerators on the node with normalized
// model names ("gaudi2" or "gaudi3").
func (g *GaudiProvider) Devices(ctx context.Context) ([]provider.Device, error) {
	readings, err := g.detectDevices(ctx)
	if err != nil {
		return nil, err
	}
	devs := make([]provider.Device, 0, len(readings))
	for _, r := range readings {
		devs = append(devs, provider.Device{
			ID:   r.id,
			Name: r.model,
			Type: "gpu",
		})
	}
	return devs, nil
}

// IdlePower returns the current total power draw in watts across all Gaudi
// accelerators on the node and records the baseline reading.
func (g *GaudiProvider) IdlePower(ctx context.Context) (float64, error) {
	readings, err := g.detectDevices(ctx)
	if err != nil {
		return 0, err
	}
	var totalW float64
	for _, r := range readings {
		totalW += r.powerWatts
	}
	g.mu.Lock()
	g.idleWatts = totalW
	g.mu.Unlock()
	return totalW, nil
}

// BeginWindow snapshots cumulative energy (or power + timestamp when no
// hardware energy counter is exposed) at the start of a measurement window.
func (g *GaudiProvider) BeginWindow(ctx context.Context, windowID string) error {
	readings, err := g.detectDevices(ctx)
	if err != nil {
		return err
	}
	var sumEnergy, sumPower float64
	allEnergy := len(readings) > 0
	for _, r := range readings {
		sumPower += r.powerWatts
		if r.hasEnergy {
			sumEnergy += r.energyJ
		} else {
			allEnergy = false
		}
	}

	g.mu.Lock()
	g.windows[windowID] = &windowSnapshot{
		startTime:    g.now(),
		startEnergyJ: sumEnergy,
		startPowerW:  sumPower,
		hasHWEnergy:  allEnergy,
	}
	g.mu.Unlock()
	return nil
}

// EndWindow returns the Joules consumed since BeginWindow across all Gaudi
// devices on the node. Negative counter deltas (e.g. driver reset) are clamped
// to 0.
func (g *GaudiProvider) EndWindow(ctx context.Context, windowID string) (float64, error) {
	g.mu.Lock()
	snap, ok := g.windows[windowID]
	delete(g.windows, windowID)
	g.mu.Unlock()
	if !ok {
		return 0, fmt.Errorf("window %q not found", windowID)
	}

	readings, err := g.detectDevices(ctx)
	if err != nil {
		return 0, err
	}

	var endEnergy, endPower float64
	allEnergy := len(readings) > 0
	for _, r := range readings {
		endPower += r.powerWatts
		if r.hasEnergy {
			endEnergy += r.energyJ
		} else {
			allEnergy = false
		}
	}

	if snap.hasHWEnergy && allEnergy {
		joules := endEnergy - snap.startEnergyJ
		if joules < 0 {
			joules = 0
		}
		return joules, nil
	}

	elapsed := g.now().Sub(snap.startTime).Seconds()
	if elapsed <= 0 {
		return 0, nil
	}
	avgPower := (snap.startPowerW + endPower) / 2.0
	joules := avgPower * elapsed
	if joules < 0 {
		joules = 0
	}
	return joules, nil
}

// DeviceEnergyJoules returns cumulative energy per Gaudi device in Joules,
// keyed by device ID. Uses hardware energy counters when exposed, otherwise
// integrates power draw monotonically per device.
func (g *GaudiProvider) DeviceEnergyJoules(ctx context.Context) (map[string]float64, error) {
	readings, err := g.detectDevices(ctx)
	if err != nil {
		return nil, err
	}

	now := g.now()
	out := make(map[string]float64, len(readings))

	g.mu.Lock()
	defer g.mu.Unlock()

	for _, r := range readings {
		if r.hasEnergy {
			out[r.id] = r.energyJ
			continue
		}
		st, ok := g.softEnergy[r.id]
		if !ok {
			st = &softEnergyState{lastTime: now, lastPowerW: r.powerWatts}
			g.softEnergy[r.id] = st
		} else {
			dt := now.Sub(st.lastTime).Seconds()
			if dt > 0 {
				st.totalJ += ((st.lastPowerW + r.powerWatts) / 2.0) * dt
			}
			st.lastTime = now
			st.lastPowerW = r.powerWatts
		}
		out[r.id] = st.totalJ
	}
	return out, nil
}

// detectDevices reads Gaudi devices from sysfs first, falling back to hl-smi
// if sysfs yields no devices.
func (g *GaudiProvider) detectDevices(ctx context.Context) ([]deviceReading, error) {
	if readings, err := g.readSysfs(g.sysfsRoot); err == nil && len(readings) > 0 {
		return readings, nil
	}
	if g.sysfsRoot == defaultSysfsRoot {
		if readings, err := g.readSysfs(accelSysfsRoot); err == nil && len(readings) > 0 {
			return readings, nil
		}
	}
	if readings, err := g.readHLSmi(ctx); err == nil && len(readings) > 0 {
		return readings, nil
	}
	return nil, fmt.Errorf("no Intel Gaudi devices detected via sysfs (%s) or hl-smi", g.sysfsRoot)
}

func (g *GaudiProvider) readSysfs(root string) ([]deviceReading, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}

	var names []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "hl") || strings.HasPrefix(name, "accel") {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	var readings []deviceReading
	for _, name := range names {
		devDir := filepath.Join(root, name)
		devType := readTrimmed(filepath.Join(devDir, "device_type"))
		if devType == "" {
			devType = readTrimmed(filepath.Join(devDir, "device", "device_type"))
		}
		model := normalizeGaudiModel(devType)
		if model == "" {
			// Skip non-Gaudi / control devices (e.g. hl_controlD* or non-habana accel).
			if strings.Contains(name, "control") {
				continue
			}
			// If device_type is missing on an accel* node, check vendor/name.
			if strings.HasPrefix(name, "accel") {
				continue
			}
			model = "gaudi2"
		}

		id := readTrimmed(filepath.Join(devDir, "uuid"))
		if id == "" {
			id = readTrimmed(filepath.Join(devDir, "serial"))
		}
		if id == "" {
			id = name
		}

		powerW, _ := readSysfsPowerWatts(devDir)
		energyJ, hasEnergy := readSysfsEnergyJoules(devDir)

		readings = append(readings, deviceReading{
			id:         id,
			model:      model,
			powerWatts: powerW,
			energyJ:    energyJ,
			hasEnergy:  hasEnergy,
		})
	}
	return readings, nil
}

func (g *GaudiProvider) readHLSmi(ctx context.Context) ([]deviceReading, error) {
	out, err := g.runCmd(ctx, g.hlSmiPath,
		"--query-aip=index,name,uuid,power.draw,energy.total",
		"--format=csv,noheader,nounits",
	)
	if err != nil {
		return nil, err
	}

	var readings []deviceReading
	for _, rawLine := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 4 {
			continue
		}
		idx := strings.TrimSpace(parts[0])
		name := strings.TrimSpace(parts[1])
		uuid := strings.TrimSpace(parts[2])
		powerStr := strings.TrimSpace(parts[3])

		id := uuid
		if id == "" || strings.EqualFold(id, "N/A") {
			id = "hl" + idx
		}

		model := normalizeGaudiModel(name)
		if model == "" {
			model = "gaudi2"
		}

		powerW, _ := strconv.ParseFloat(powerStr, 64)

		var energyJ float64
		var hasEnergy bool
		if len(parts) >= 5 {
			energyStr := strings.TrimSpace(parts[4])
			if energyStr != "" && !strings.EqualFold(energyStr, "N/A") {
				if v, err := strconv.ParseFloat(energyStr, 64); err == nil {
					energyJ = v
					hasEnergy = true
				}
			}
		}

		readings = append(readings, deviceReading{
			id:         id,
			model:      model,
			powerWatts: powerW,
			energyJ:    energyJ,
			hasEnergy:  hasEnergy,
		})
	}
	return readings, nil
}

// normalizeGaudiModel maps Habana driver strings (e.g. "GAUDI2", "GAUDI2B",
// "HL-225", "GAUDI3", "HL-325L") to "gaudi2" or "gaudi3".
func normalizeGaudiModel(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(s, "gaudi3"), strings.Contains(s, "hl-325"), strings.Contains(s, "hl325"):
		return "gaudi3"
	case strings.Contains(s, "gaudi2"), strings.Contains(s, "hl-225"), strings.Contains(s, "hl225"):
		return "gaudi2"
	default:
		return ""
	}
}

func readSysfsPowerWatts(devDir string) (float64, bool) {
	// 1. Standard Linux hwmon power1_input (microwatts).
	if matches, err := filepath.Glob(filepath.Join(devDir, "hwmon", "hwmon*", "power1_input")); err == nil && len(matches) > 0 {
		if uw, ok := readFloat(matches[0]); ok {
			return uw / 1_000_000.0, true
		}
	}
	// 2. Direct power_input (microwatts).
	if uw, ok := readFloat(filepath.Join(devDir, "power_input")); ok {
		return uw / 1_000_000.0, true
	}
	// 3. Habana driver power/curr (milliwatts).
	if mw, ok := readFloat(filepath.Join(devDir, "power", "curr")); ok {
		return mw / 1_000.0, true
	}
	return 0, false
}

func readSysfsEnergyJoules(devDir string) (float64, bool) {
	// 1. Standard Linux hwmon energy1_input (microjoules).
	if matches, err := filepath.Glob(filepath.Join(devDir, "hwmon", "hwmon*", "energy1_input")); err == nil && len(matches) > 0 {
		if uj, ok := readFloat(matches[0]); ok {
			return uj / 1_000_000.0, true
		}
	}
	// 2. Direct energy_input (microjoules).
	if uj, ok := readFloat(filepath.Join(devDir, "energy_input")); ok {
		return uj / 1_000_000.0, true
	}
	return 0, false
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readFloat(path string) (float64, bool) {
	s := readTrimmed(path)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
