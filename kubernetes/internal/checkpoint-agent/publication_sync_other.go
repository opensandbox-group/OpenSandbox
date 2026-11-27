//go:build !linux

package checkpointagent

// Runtime checkpoint publication is deployed on Linux nodes. Other platforms
// can exercise record validation and atomic file writes, but do not establish
// crash-durability acceptance for a Linux node.
func syncPublicationDirectories(string) error { return nil }
