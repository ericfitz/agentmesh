package kit

func LockCaller() {}
func LockWrap()   { LockCaller() }
