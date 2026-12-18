package worker

import (
	"bufio"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// machineAd is the part of the slot's ad the worker needs: plain literals.
type machineAd map[string]string

// readMachineAd reads the file HTCondor leaves in the job's scratch directory.
// Attribute names are case-insensitive, so they are kept in lower case.
func readMachineAd(file string) machineAd {
	ad, _ := readAd(file)
	return ad
}

// readAd reads an ad in the long form of condor_status -l, and reports whether
// the file could be opened.
func readAd(file string) (machineAd, bool) {
	ad := machineAd{}
	f, err := os.Open(file) //nolint:gosec // named by HTCondor
	if err != nil {
		return ad, false
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " = ")
		if !ok {
			continue
		}
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		}
		ad[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return ad, true
}

// hardware names the kind of machine this is. Machines with the same name are
// expected to perform alike.
func (ad machineAd) hardware() string {
	name := ad["gpus_devicename"]
	if name == "" {
		name = ad["cudadevicename"]
	}
	if name != "" {
		n := 0
		for _, g := range strings.Split(ad["assignedgpus"], ",") {
			if strings.TrimSpace(g) != "" {
				n++
			}
		}
		if n > 1 {
			name = strconv.Itoa(n) + "x " + name
		}
		return name
	}
	if s := platformHardware(); s != "" {
		return s
	}
	return runtime.GOOS + "/" + runtime.GOARCH
}

func (ad machineAd) reliable(attr string) bool {
	return attr != "" && strings.EqualFold(ad[strings.ToLower(attr)], "true")
}

func (ad machineAd) machine() string {
	if m := ad["machine"]; m != "" {
		return m
	}
	h, _ := os.Hostname()
	return h
}
