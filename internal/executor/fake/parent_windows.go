package fake

// The worker is contained in a kill-on-close job before its first instruction.
// Parent exit closes that job, including any grandchildren.
func watchParent(int) func() { return func() {} }
