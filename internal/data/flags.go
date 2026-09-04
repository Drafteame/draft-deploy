// Package data holds process-wide state shared between commands.
package data

type flags struct {
	WorkingDir string
}

// Flags holds the values of the root command's persistent flags.
var Flags = flags{}
