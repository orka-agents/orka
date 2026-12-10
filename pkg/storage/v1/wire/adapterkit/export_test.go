package adapterkit

import "time"

func SetProbeTimeouts(read, idle time.Duration) (restore func()) {
	previousRead, previousIdle := probeReadTimeout, probeIdleTimeout
	probeReadTimeout, probeIdleTimeout = read, idle
	return func() { probeReadTimeout, probeIdleTimeout = previousRead, previousIdle }
}

func SetKubernetesAPI(server, caFile, tokenFile string) (restore func()) {
	previous := inCluster
	inCluster = kubernetesAPI{server: func() (string, error) { return server, nil }, caFile: caFile, tokenFile: tokenFile}
	return func() { inCluster = previous }
}
