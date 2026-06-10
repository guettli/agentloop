// Package apiv1 carries the generated server boundary for the Web UI's v1
// HTTP+JSON API.
//
// Everything in this package except this file is regenerated from
// ../../../api/openapi.yaml by oapi-codegen (see `go:generate` below). Do
// not edit the generated file directly — change the spec instead and run
// `go generate ./...` (or `task generate`).
//
// Adding handler logic on top of the generated `ServerInterface` is the job
// of a follow-up issue in the SPA-rewrite series (#254); this package only
// guarantees the contract compiles.
package apiv1

//go:generate go tool oapi-codegen -config oapi-codegen.yaml ../../../api/openapi.yaml
