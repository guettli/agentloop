// This file is owned by `dagger develop`: it will be rewritten on the next
// run to pull in the engine-pinned versions of the Dagger Go SDK and its
// transitive deps. The only thing we hand-author is the module name (the
// Dagger Go SDK convention is `main`) and the `golang.org/x/sync` require we
// use for the parallel `Check` fan-out in main.go; everything else lands via
// codegen.
module main

go 1.23.0

require golang.org/x/sync v0.10.0
