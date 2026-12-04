package bosgame

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const gib = 1 << 30

// HostMemory is a snapshot of the memory that matters for loading a model on
// an APU: system RAM (MemAvailable) and the amdgpu GTT aperture that ROCm and
// Vulkan allocate from.
type HostMemory struct {
	MemTotal     uint64 `json:"memTotal"`
	MemAvailable uint64 `json:"memAvailable"`
	HasGTT       bool   `json:"hasGTT"`
	GTTTotal     uint64 `json:"gttTotal"`
	GTTUsed      uint64 `json:"gttUsed"`
	GTTDevice    string `json:"gttDevice,omitempty"`
}

// GTTFree is the unused part of the GTT aperture.
func (m HostMemory) GTTFree() uint64 {
	if m.GTTUsed >= m.GTTTotal {
		return 0
	}
	return m.GTTTotal - m.GTTUsed
}

// MemoryReader returns the current host memory.
type MemoryReader func() (HostMemory, error)

// SysMemoryReader reads /proc/meminfo and amdgpu sysfs under the given roots,
// so tests and containers can point it at other directories.
func SysMemoryReader(procRoot, sysRoot string) MemoryReader {
	return func() (HostMemory, error) {
		return readHostMemory(procRoot, sysRoot)
	}
}

func readHostMemory(procRoot, sysRoot string) (HostMemory, error) {
	var m HostMemory
	data, err := os.ReadFile(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return m, fmt.Errorf("leyendo meminfo: %w", err)
	}
	total, avail, err := parseMeminfo(data)
	if err != nil {
		return m, err
	}
	m.MemTotal, m.MemAvailable = total, avail

	// Pick the amdgpu device with the largest GTT; on the Strix Halo APU
	// there is a single card, but a discrete GPU may also be present.
	cards, _ := filepath.Glob(filepath.Join(sysRoot, "class", "drm", "card*", "device", "mem_info_gtt_total"))
	for _, totalPath := range cards {
		dir := filepath.Dir(totalPath)
		t, okT := readUint(totalPath)
		u, okU := readUint(filepath.Join(dir, "mem_info_gtt_used"))
		if !okT || !okU || t == 0 {
			continue
		}
		if !m.HasGTT || t > m.GTTTotal {
			m.HasGTT, m.GTTTotal, m.GTTUsed = true, t, u
			m.GTTDevice = filepath.Base(filepath.Dir(dir))
		}
	}
	return m, nil
}

// parseMeminfo extracts MemTotal and MemAvailable, in bytes.
func parseMeminfo(data []byte) (total, avail uint64, err error) {
	var haveTotal, haveAvail bool
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		key, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		v, perr := strconv.ParseUint(fields[0], 10, 64)
		if perr != nil {
			continue
		}
		if len(fields) > 1 && strings.EqualFold(fields[1], "kB") {
			v *= 1024
		}
		switch key {
		case "MemTotal":
			total, haveTotal = v, true
		case "MemAvailable":
			avail, haveAvail = v, true
		}
	}
	if !haveTotal || !haveAvail {
		return 0, 0, fmt.Errorf("meminfo sin MemTotal/MemAvailable")
	}
	return total, avail, nil
}

func readUint(path string) (uint64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	return v, err == nil
}

// memoryVerdict explains whether a load of needGiB fits right now.
func memoryVerdict(m HostMemory, needGiB float64, s MemorySettings) (bool, string) {
	need := needGiB * gib
	availAfter := float64(m.MemAvailable) - need
	if availAfter < s.MinAvailableAfterLoadGiB*gib {
		return false, fmt.Sprintf("MemAvailable %.1f GiB - %.1f GiB declarados deja %.1f GiB, mínimo %.1f GiB",
			float64(m.MemAvailable)/gib, needGiB, availAfter/gib, s.MinAvailableAfterLoadGiB)
	}
	if m.HasGTT {
		gttAfter := float64(m.GTTFree()) - need
		if gttAfter < s.GTTReserveGiB*gib {
			return false, fmt.Sprintf("GTT libre %.1f GiB - %.1f GiB declarados deja %.1f GiB, reserva %.1f GiB",
				float64(m.GTTFree())/gib, needGiB, gttAfter/gib, s.GTTReserveGiB)
		}
	}
	return true, ""
}
