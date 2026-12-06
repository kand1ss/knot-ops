package domain

import (
	"maps"
	"slices"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type ServiceStatus int

const (
	ServiceStatusRunning ServiceStatus = iota
	ServiceStatusStopped
	ServiceStatusFailed
	ServiceStatusStarting
	ServiceStatusStopping
)

type ServiceSpec struct {
	Name      values.ServiceName
	Command   string
	Directory string
	Depends   []values.ServiceName

	Env map[string]string
}

func (s *ServiceSpec) Clone() ServiceSpec {
	if s == nil {
		return ServiceSpec{}
	}

	dst := *s

	dst.Depends = slices.Clone(s.Depends)
	dst.Env = maps.Clone(s.Env)

	return dst
}

type ServiceSnapshot struct {
	Name       values.ServiceName
	Status     ServiceStatus
	Pid        uint32
	UptimeSecs uint64

	Drifted  bool
	Orphaned bool

	Extra map[string]string
}
