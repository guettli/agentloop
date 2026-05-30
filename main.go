// Command agentloop runs agents on issues.
//
// It is meant to be invoked periodically (e.g. from cron). On each invocation
// it acquires a global lock, then for every loops/*/config.yaml it runs the
// reconcile and for-each steps described in README.md ("Loop").
package main

import (
	"log"
)

func main() {
	log.SetFlags(0)
	if err := run(); err != nil {
		log.Fatalf("agentloop: %v", err)
	}
}

// run is the cron entrypoint. The individual steps are implemented
// incrementally; see README.md "Loop".
func run() error {
	return nil
}
