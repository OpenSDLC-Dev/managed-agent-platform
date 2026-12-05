// Command triagecheck validates an issue-triage reply against the contributor schema.
package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/google/jsonschema-go/jsonschema"
)

//go:embed schema.json
var schemaData []byte

func validate(reply []byte) error {
	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaData, &schema); err != nil {
		return err
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return err
	}
	var result any
	if err := json.Unmarshal(reply, &result); err != nil {
		return err
	}
	return resolved.Validate(result)
}

func run() error {
	reply, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	return validate(reply)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("triage result: OK")
}
