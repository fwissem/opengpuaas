package portal

// versionsText is a pool's driver and CUDA versions in one line, as the
// Inventory and Admin Pools pages show it under the pool's heading.
func versionsText(driverVersion, cudaVersion string) string {
	if driverVersion == "" && cudaVersion == "" {
		return "Driver and CUDA versions not published"
	}
	or := func(v string) string {
		if v == "" {
			return "not published"
		}
		return v
	}
	return "Driver " + or(driverVersion) + ", CUDA " + or(cudaVersion)
}

// VersionsText is versionsText of the pool, for the templates.
func (v PoolView) VersionsText() string { return versionsText(v.DriverVersion, v.CUDAVersion) }
