package shim

// SetResources records new resource limits of the container, such as of an
// in-place pod resize. A restore creates the container from the bundle, so
// without this it would go back to the limits the pod started with. resources
// is the JSON of an OCI LinuxResources, unset fields are kept. The caller holds
// CheckpointRestore.
func (c *Container) SetResources(resources []byte) error {
	spec, err := setBundleResources(c.Bundle, resources)
	if err != nil {
		return err
	}
	if c.cfg.Spec != nil && c.cfg.Spec.Linux != nil && spec.Linux != nil {
		c.cfg.Spec.Linux.Resources = spec.Linux.Resources
	}
	return nil
}

// EndCPUBoost puts the limits of a boost back, so that it can't overwrite
// limits which are set afterwards. The caller holds CheckpointRestore.
func (c *Container) EndCPUBoost() {
	// the kubelet sets the pod cgroup before it resizes the container, so the
	// weight in it is already the new one, even if it equals the boosted one
	c.cpuBoost.keepWeight()
	c.cpuBoost.finish()
}
