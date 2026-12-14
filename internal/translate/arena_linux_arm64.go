package translate

// reserveCode reserves the arena's address space (reserveProtected).
func reserveCode() ([]byte, error) { return reserveProtected() }

// writable makes the arena's pages win writable (protectWritable).
func writable(win []byte) error { return protectWritable(win) }

// executable makes the arena's pages win executable (protectExecutable).
func executable(win []byte) error { return protectExecutable(win) }
