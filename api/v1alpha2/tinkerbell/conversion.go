package tinkerbell

// Hub marks Hardware as the conversion hub: v1alpha1 converts to and from it.
// See https://book.kubebuilder.io/multiversion-tutorial/conversion-concepts
func (*Hardware) Hub() {}

// Hub marks Workflow as the conversion hub: v1alpha1 converts to and from it.
// See https://book.kubebuilder.io/multiversion-tutorial/conversion-concepts
func (*Workflow) Hub() {}

// Hub marks HardwareList as the conversion hub: v1alpha1 converts to and from it.
func (*HardwareList) Hub() {}

// Hub marks WorkflowList as the conversion hub: v1alpha1 converts to and from it.
func (*WorkflowList) Hub() {}
