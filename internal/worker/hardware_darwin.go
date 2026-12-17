package worker

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// platformHardware names an Apple machine by its chip and memory, since
// HTCondor does not discover Apple GPUs.
func platformHardware() string {
	chip, err := unix.Sysctl("machdep.cpu.brand_string")
	if err != nil {
		return ""
	}
	if mem, err := unix.SysctlUint64("hw.memsize"); err == nil {
		return fmt.Sprintf("%s %dGB", chip, mem>>30)
	}
	return chip
}
