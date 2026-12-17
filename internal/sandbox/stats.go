package sandbox

import (
	"context"
	"encoding/json"

	"github.com/docker/docker/api/types/container"
)

// Stats is a one-shot resource snapshot of the sandbox container.
type Stats struct {
	CPUPercent float64 `json:"cpu_percent"`
	MemUsage   int64   `json:"mem_usage"`
	MemLimit   int64   `json:"mem_limit"`
	MemPercent float64 `json:"mem_percent"`
	NetRx      int64   `json:"net_rx"`
	NetTx      int64   `json:"net_tx"`
	PIDs       int64   `json:"pids"`
	Scope      string  `json:"scope,omitempty"`
}

// Stats collects CPU, memory, network and PID usage for the sandbox.
func (m *Manager) Stats(ctx context.Context) (*Stats, error) {
	if m.isLocal() {
		return m.localStats(ctx)
	}
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	meta, err := m.ensure(ctx, false)
	if err != nil {
		return nil, err
	}
	resp, err := m.docker().ContainerStatsOneShot(ctx, meta.ContainerID)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var v container.StatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return nil, err
	}
	out := &Stats{}
	if v.MemoryStats.Limit > 0 {
		usage := int64(v.MemoryStats.Usage)
		cache := int64(v.MemoryStats.Stats["inactive_file"])
		if cache == 0 {
			cache = int64(v.MemoryStats.Stats["total_inactive_file"])
		}
		if cache > 0 && cache < usage {
			usage -= cache
		}
		out.MemUsage = usage
		out.MemLimit = int64(v.MemoryStats.Limit)
		out.MemPercent = float64(usage) / float64(out.MemLimit) * 100
	}
	cpuDelta := float64(v.CPUStats.CPUUsage.TotalUsage) - float64(v.PreCPUStats.CPUUsage.TotalUsage)
	systemDelta := float64(v.CPUStats.SystemUsage) - float64(v.PreCPUStats.SystemUsage)
	online := v.CPUStats.OnlineCPUs
	if online == 0 {
		online = uint32(len(v.CPUStats.CPUUsage.PercpuUsage))
	}
	if systemDelta > 0 && cpuDelta > 0 {
		out.CPUPercent = cpuDelta / systemDelta * float64(online) * 100
	}
	for _, n := range v.Networks {
		out.NetRx += int64(n.RxBytes)
		out.NetTx += int64(n.TxBytes)
	}
	out.PIDs = int64(v.PidsStats.Current)
	return out, nil
}
