package common

// Capabilities reports what the model a session talks to can accept. Each field
// is a probe function rather than a value: it is read when a tool is asked to
// describe itself, so a /model switch that swaps the client is honoured without
// re-registering tools.
//
// It carries only what tool registration needs. Nothing here changes how an
// image already in history is rendered: the request path is capability-blind.
type Capabilities struct {
	// Vision reports whether the model accepts image input. It decides whether
	// read_file advertises that it can return an image.
	Vision func() bool
}

// HasVision is nil-safe: an unset probe means the capability is absent.
func (c Capabilities) HasVision() bool { return c.Vision != nil && c.Vision() }
