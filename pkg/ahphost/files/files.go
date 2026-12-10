// Package files serves the host's file system: the resource* commands and
// resource watches.
package files

import (
	"sync"

	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

// FolderPolicy says where writes may go.
type FolderPolicy interface {
	Allows(dir string) bool
}

type Files struct {
	hub   *protocol.Hub
	trust FolderPolicy
	// writes serializes changes to the file system.
	writes sync.Mutex
}

func New(hub *protocol.Hub, trust FolderPolicy) *Files {
	return &Files{hub: hub, trust: trust}
}

func (f *Files) Register(s *protocol.Server) {
	protocol.HandleQuery(s, "resourceList", protocol.Pure(resourceList))
	protocol.HandleQuery(s, "resourceResolve", protocol.Pure(resourceResolve))
	protocol.HandleQuery(s, "resourceRead", protocol.Pure(resourceRead))
	protocol.HandleQuery(s, "resourceRequest", protocol.Pure(f.resourceRequest))
	protocol.Handle(s, "resourceWrite", protocol.Pure(f.resourceWrite))
	protocol.Handle(s, "resourceMkdir", protocol.Pure(f.resourceMkdir))
	protocol.Handle(s, "resourceDelete", protocol.Pure(f.resourceDelete))
	protocol.Handle(s, "resourceMove", protocol.Pure(f.resourceMove))
	protocol.Handle(s, "resourceCopy", protocol.Pure(f.resourceCopy))
	protocol.Handle(s, "createResourceWatch", protocol.Pure(f.createResourceWatch))
}
