package web

import (
	"regexp"
	"strconv"
	"strings"
)

const defaultVirshOverviewService = "virsh-running"

// Package-level opt-in for the Virtual Machines overview table.
// Default: disabled — enable via web.SetVirshOverview from config.
var (
	virshOverviewEnabled bool
	virshOverviewService = defaultVirshOverviewService
)

// SetVirshOverview enables or disables parsing a Monit program check into a
// dedicated Virtual Machines overview table. serviceName defaults to
// "virsh-running" when empty.
func SetVirshOverview(enabled bool, serviceName string) {
	virshOverviewEnabled = enabled
	if serviceName != "" {
		virshOverviewService = serviceName
	} else {
		virshOverviewService = defaultVirshOverviewService
	}
}

// VirshVM is one row from `virsh list --state-running --title`.
type VirshVM struct {
	ID     int
	Name   string
	Status string
	Title  string
}

// VirshOverview is the host-overview "Virtual Machines" table built from a
// configured Monit program check (still type 7 underneath).
type VirshOverview struct {
	ServiceName string
	ExitStatus  int
	Monitor     int
	StatusOK    bool
	VMs         []VirshVM
}

var virshRowRE = regexp.MustCompile(`^\s*(\d+)\s+(\S+)\s+(\S+)\s+(.*\S)\s*$`)

// parseVirshList parses `virsh list --state-running --title` output (EN/DE).
func parseVirshList(output string) []VirshVM {
	var vms []VirshVM
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(strings.TrimSpace(line), "-") {
			continue
		}
		// Skip header: "Id Name Status Title/Titel"
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(trim), "id") && strings.Contains(strings.ToLower(trim), "name") {
			continue
		}
		m := virshRowRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		id, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		vms = append(vms, VirshVM{
			ID:     id,
			Name:   m[2],
			Status: m[3],
			Title:  m[4],
		})
	}
	return vms
}

// buildVirshOverview extracts and parses the configured program check.
// Returns nil when the host has no such service.
func buildVirshOverview(hostID string, services []Service) *VirshOverview {
	name := virshOverviewService
	var svc *Service
	for i := range services {
		if services[i].Name == name && services[i].Type == 7 {
			svc = &services[i]
			break
		}
	}
	if svc == nil {
		return nil
	}
	out := &VirshOverview{
		ServiceName: svc.Name,
		Monitor:     svc.Monitor,
		StatusOK:    svc.Status == 0,
	}
	if svc.ExitStatus != nil {
		out.ExitStatus = *svc.ExitStatus
	}
	if pm, err := getProgramMetrics(hostID, svc.Name); err == nil && pm != nil {
		out.ExitStatus = pm.ExitStatus
		out.VMs = parseVirshList(pm.Output)
	}
	return out
}

// withoutVirshProgram drops the configured virsh program from overview groups
// so it is only shown in the dedicated Virtual Machines table.
func withoutVirshProgram(services []Service) []Service {
	name := virshOverviewService
	out := make([]Service, 0, len(services))
	for _, s := range services {
		if s.Name == name && s.Type == 7 {
			continue
		}
		out = append(out, s)
	}
	return out
}

// attachVirshOverview fills Virsh when enabled and rebuilds ServiceGroups.
func attachVirshOverview(host *HostWithServices) {
	if !virshOverviewEnabled {
		host.Virsh = nil
		host.ServiceGroups = buildServiceTypeGroups(host.Services)
		return
	}
	host.Virsh = buildVirshOverview(host.ID, host.Services)
	grouped := host.Services
	if host.Virsh != nil {
		grouped = withoutVirshProgram(host.Services)
	}
	host.ServiceGroups = buildServiceTypeGroups(grouped)
}
