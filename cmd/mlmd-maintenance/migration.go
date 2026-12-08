// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

func runMigration(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New("missing migration arguments")
	}
	cmd := exec.CommandContext(ctx, "/bin/mlmd-migrate", args[1:]...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	report, err := os.CreateTemp("/scratch", "mlmd-migration-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(report.Name())
	defer report.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	// Retain a bounded local copy. CLI diagnostics can contain private source IDs.
	const limit = 64 << 20
	n, copyErr := io.Copy(report, io.LimitReader(pipe, limit+1))
	if n > limit || copyErr != nil {
		_ = cmd.Process.Kill()
	}
	if err := cmd.Wait(); err != nil || copyErr != nil || n > limit {
		return errors.New("MLMD migration failed or exceeded its result budget")
	}
	if _, err := report.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := verifyMigrationReport(report, strings.Split(args[0], ",")); err != nil {
		return err
	}
	return os.WriteFile("/dev/termination-log", []byte(`{"version":1,"status":"complete"}`), 0600)
}

func verifyMigrationReport(r io.Reader, allowed []string) error {
	var report struct {
		Status         string         `json:"status"`
		MigratedByKind map[string]int `json:"migrated_by_kind"`
		Skipped        *[]struct {
			Kind   string `json:"kind"`
			Reason string `json:"reason"`
		} `json:"skipped"`
	}
	decoder := json.NewDecoder(r)
	if err := decoder.Decode(&report); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || report.Status != "complete" {
		return errors.New("malformed MLMD migration completion evidence")
	}
	for _, kind := range []string{"execution", "artifact", "event"} {
		count, exists := report.MigratedByKind[kind]
		if !exists || count < 0 {
			return errors.New("the CLI did not provide the original migration report needed to verify skips")
		}
	}
	if report.Skipped != nil {
		for _, skip := range *report.Skipped {
			if skip.Kind == "" || skip.Reason == "" || !slices.Contains(allowed, skip.Kind+"/"+skip.Reason) {
				return errors.New("MLMD migration returned an unqualified skip")
			}
		}
	}
	return nil
}
