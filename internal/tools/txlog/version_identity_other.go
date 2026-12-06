//go:build !darwin && !linux

package txlog

import "os"

// On platforms without a serialisable stat identity, use the portable file
// version (modification time and contents).
func fileIdentity(os.FileInfo) string { return "" }
