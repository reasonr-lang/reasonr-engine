package testrun

import (
	"os"
	"runtime/pprof"
)

// CPUProfile starts a CPU profile written to path (reasonrd test and perf
// --cpuprofile, compiler plan 0055, G0); stop ends it.
func CPUProfile(path string) (stop func(), err error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		pprof.StopCPUProfile()
		f.Close()
	}, nil
}
