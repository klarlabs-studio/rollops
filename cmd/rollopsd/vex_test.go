package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// .nox/vex.json records, per advisory, that the image ships a fixed package
// although the base layer nox reads still carries an affected one: nox does
// not model `apk upgrade` or an apk floor. Such a statement is true only
// while every Alpine stage of the Dockerfile floors the package at the fixed
// version. This test holds the two together: drop or lower the floor, and the
// statement fails instead of hiding a finding that became true again.

type vexDocument struct {
	Statements []struct {
		Vulnerability struct {
			ID string `json:"@id"`
		} `json:"vulnerability"`
		Status   string `json:"status"`
		Products []struct {
			Subcomponents []struct {
				ID string `json:"@id"`
			} `json:"subcomponents"`
		} `json:"products"`
	} `json:"statements"`
}

var (
	apkPurl  = regexp.MustCompile(`^pkg:apk/alpine/([a-z0-9][a-z0-9.+_-]*)@([0-9][0-9.]*-r[0-9]+)(\?.*)?$`)
	stageRe  = regexp.MustCompile(`(?m)^FROM\s+(\S+)`)
	floorFmt = `'%s>=([0-9][0-9.]*-r[0-9]+)'`
)

// vexFloorGaps reports every "fixed" statement whose package is not floored at
// its fixed version, or later, in each Alpine stage.
func vexFloorGaps(vexJSON, dockerfile string) error {
	var doc vexDocument
	if err := json.Unmarshal([]byte(vexJSON), &doc); err != nil {
		return fmt.Errorf("parse VEX: %w", err)
	}
	stages := alpineStages(dockerfile)
	if len(stages) == 0 {
		return fmt.Errorf("no Alpine stage in the Dockerfile")
	}
	var gaps []string
	for _, st := range doc.Statements {
		if st.Status != "fixed" {
			continue
		}
		fixes := 0
		for _, p := range st.Products {
			for _, sub := range p.Subcomponents {
				m := apkPurl.FindStringSubmatch(sub.ID)
				if m == nil {
					continue
				}
				fixes++
				for _, stage := range stages {
					floor := regexp.MustCompile(fmt.Sprintf(floorFmt, regexp.QuoteMeta(m[1]))).FindStringSubmatch(stage.body)
					if floor == nil || compareAPK(floor[1], m[2]) < 0 {
						gaps = append(gaps, fmt.Sprintf("%s: stage %d (FROM %s) does not floor %s at %s",
							st.Vulnerability.ID, stage.index, stage.from, m[1], m[2]))
					}
				}
			}
		}
		if fixes == 0 {
			gaps = append(gaps, st.Vulnerability.ID+": a fixed statement names no pkg:apk/alpine subcomponent with its fixed version")
		}
	}
	if len(gaps) > 0 {
		return fmt.Errorf("%s", strings.Join(gaps, "\n"))
	}
	return nil
}

// alpineStage is one Alpine-based stage: its position among the stages, the
// image it builds FROM, and its instructions.
type alpineStage struct {
	index int
	from  string
	body  string
}

// alpineStages returns every Alpine-based stage in order. Stages are told
// apart by position: two stages can build FROM the same image.
func alpineStages(dockerfile string) []alpineStage {
	idx := stageRe.FindAllStringSubmatchIndex(dockerfile, -1)
	var out []alpineStage
	for i, loc := range idx {
		end := len(dockerfile)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		from := dockerfile[loc[2]:loc[3]]
		if strings.Contains(from, "alpine") {
			out = append(out, alpineStage{index: i, from: from, body: dockerfile[loc[0]:end]})
		}
	}
	return out
}

// compareAPK orders Alpine versions of the form 1.38.0-r13.
func compareAPK(a, b string) int {
	parse := func(v string) []int {
		ver, rel, _ := strings.Cut(v, "-r")
		var out []int
		for _, part := range strings.Split(ver, ".") {
			n, _ := strconv.Atoi(part)
			out = append(out, n)
		}
		r, _ := strconv.Atoi(rel)
		return append(out, -1, r) // -1 separates the release from the version
	}
	x, y := parse(a), parse(b)
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] != y[i] {
			if x[i] < y[i] {
				return -1
			}
			return 1
		}
	}
	return len(x) - len(y)
}

func TestVEXFloorGaps(t *testing.T) {
	const vex = `{"statements":[{"vulnerability":{"@id":"ALPINE-CVE-2026-38755"},"status":"fixed",
		"products":[{"@id":"pkg:oci/rollopsd","subcomponents":[{"@id":"pkg:apk/alpine/busybox@1.38.0-r13?distro=alpine-3.25"}]}]}]}`
	dockerfile := func(build, runtime string) string {
		return "FROM golang:1.27.5-alpine@sha256:x AS build\nRUN apk add --no-cache git " + build +
			"\nFROM alpine:3.25@sha256:y\nRUN apk add --no-cache " + runtime + "\n"
	}
	for _, c := range []struct {
		name, vex, dockerfile string
		ok                    bool
	}{
		{"both stages floored", vex, dockerfile("'busybox>=1.38.0-r13'", "'busybox>=1.38.0-r13'"), true},
		{"a later floor", vex, dockerfile("'busybox>=1.38.0-r14'", "'busybox>=1.39.0-r0'"), true},
		{"build stage not floored", vex, dockerfile("", "'busybox>=1.38.0-r13'"), false},
		{"runtime floor below the fix", vex, dockerfile("'busybox>=1.38.0-r13'", "'busybox>=1.38.0-r9'"), false},
		{"r9 is not above r13", vex, dockerfile("'busybox>=1.38.0-r9'", "'busybox>=1.38.0-r13'"), false},
		{"fixed without a version", `{"statements":[{"vulnerability":{"@id":"X"},"status":"fixed","products":[{"@id":"pkg:oci/rollopsd"}]}]}`,
			dockerfile("'busybox>=1.38.0-r13'", "'busybox>=1.38.0-r13'"), false},
		{"two stages from one image, one not floored", vex,
			"FROM alpine:3.25@sha256:y AS tools\nRUN apk add --no-cache curl\n" + dockerfile("'busybox>=1.38.0-r13'", "'busybox>=1.38.0-r13'"), false},
		{"not_affected needs no floor", `{"statements":[{"vulnerability":{"@id":"X"},"status":"not_affected"}]}`, dockerfile("", ""), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := vexFloorGaps(c.vex, c.dockerfile); (err == nil) != c.ok {
				t.Fatalf("vexFloorGaps = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestShippedVEXMatchesTheDockerfileFloors(t *testing.T) {
	root := filepath.Join("..", "..")
	vex, err := os.ReadFile(filepath.Join(root, ".nox", "vex.json"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if err := vexFloorGaps(string(vex), string(dockerfile)); err != nil {
		t.Fatal(err)
	}
}
