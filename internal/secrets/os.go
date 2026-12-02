package secrets

import "os"

// osGetenv and osReadFile are the defaults of Options.Getenv and
// Options.ReadFile.
var (
	osGetenv   = os.Getenv
	osReadFile = os.ReadFile
)
