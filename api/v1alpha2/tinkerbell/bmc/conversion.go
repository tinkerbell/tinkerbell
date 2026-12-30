package bmc

// Hub marks Job as the conversion hub: v1alpha1 converts to and from it.
// See https://book.kubebuilder.io/multiversion-tutorial/conversion-concepts
func (*Job) Hub() {}

// Hub marks JobList as the conversion hub: v1alpha1 converts to and from it.
func (*JobList) Hub() {}
