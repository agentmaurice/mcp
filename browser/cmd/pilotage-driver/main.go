// Command pilotage-driver is the MCP Browser driver of `am-harness pilotage`
// (AGENT-2144, lot PC5-a4 of AGENT-2100). It receives one case on stdin and
// prints one Outcome on stdout (pilotage-bench driver protocol of test-maurice).
//
// It drives the connector's own code (browser.Client over CDP and the pinned
// interaction-dom asset, through browser.CapabilitySession): it never
// re-implements the DOM. Build with `-tags benchfaults` to arm the fault hooks;
// without the tag every adverse case that needs a hook exits as blocked.
//
// Environment: PILOTAGE_AGP_BASE (fixtures server), PILOTAGE_AGP_DIR (the
// demos/agp-appels-offres directory holding the profiles), PILOTAGE_CHROME
// (optional Chrome binary).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

const connectorName = "mcp_browser"

// Outcome mirrors internal/harness/pilotage.Outcome of test-maurice (the
// bench decodes it with unknown fields refused).
type Outcome struct {
	Connector   string            `json:"connector"`
	Surface     string            `json:"surface"`
	Versions    map[string]string `json:"versions"`
	Observed    Observed          `json:"observed"`
	StepReceipt *StepReceipt      `json:"step_receipt"`
}

type Observed struct {
	Classification           string     `json:"classification"`
	Effects                  int        `json:"effects"`
	RefusalCode              string     `json:"refusal_code,omitempty"`
	FreshObservationRequired bool       `json:"fresh_observation_required"`
	TargetSubstituted        bool       `json:"target_substituted"`
	StaleResponseConfirmed   bool       `json:"stale_response_confirmed"`
	ResentBeforeReconcile    bool       `json:"resent_before_reconcile"`
	JournalSecretLeaked      bool       `json:"journal_secret_leaked"`
	JournalWithinBounds      bool       `json:"journal_within_bounds"`
	DispatchReceipt          *EffectKey `json:"dispatch_receipt,omitempty"`
	VariantsRun              []string   `json:"variants_run,omitempty"`
}

type EffectKey struct {
	OperationID  string `json:"operation_id"`
	ExecutionRef string `json:"execution_ref"`
	StepRef      string `json:"step_ref"`
}

type StepReceipt struct {
	OperationID    string `json:"operation_id"`
	ExecutionRef   string `json:"execution_ref"`
	StepRef        string `json:"step_ref"`
	Connector      string `json:"connector"`
	Classification string `json:"classification"`
}

// Input mirrors pilotage.DriverInput.
type Input struct {
	Scenario          string `json:"scenario"`
	ReferenceScenario string `json:"reference_scenario"`
	ReferenceRevision int    `json:"reference_revision"`
	Connector         string `json:"connector"`
	Surface           string `json:"surface"`
	Case              struct {
		Slug     string   `json:"slug"`
		Kind     string   `json:"kind"`
		Fault    string   `json:"fault"`
		Variants []string `json:"variants"`
	} `json:"case"`
}

func main() {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		fail(err)
	}
	var in Input
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&in); err != nil {
		fail(fmt.Errorf("entrée illisible : %w", err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	out, err := drive(ctx, in)
	if err != nil {
		fail(err)
	}
	enc := json.NewEncoder(os.Stdout)
	if err := enc.Encode(out); err != nil {
		fail(err)
	}
}

// fail exits non-zero: the bench turns it into a blocked cell with this reason,
// never into a verdict.
func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
