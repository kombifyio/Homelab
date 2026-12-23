package jobs

import "strings"

// storageNodeRefFor maps a kit node to the backup store row's server within
// its stack: a Modern Homelab's two nodes each have their own store (and
// schedule), named by the node; every other kit's one server keeps the empty
// node every existing row carries.
func storageNodeRefFor(stackKit, nodeRef string) string {
	if NormalizeStackKitRef(stackKit) == "modern-homelab" {
		switch strings.TrimSpace(nodeRef) {
		case modernHomeNodeRef, modernCloudNodeRef:
			return strings.TrimSpace(nodeRef)
		}
	}
	return ""
}
