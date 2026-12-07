// Package api holds the server code generated from api/openapi.yaml.
//
// Exact operationIds come from OperationID and OperationIDs (operation_ids.gen.go),
// never from GetSwagger, whose embedded copy carries rewritten ids.
package api

//go:generate go tool -modfile=../../tools.mod oapi-codegen -config ../../api/oapi-codegen.yaml ../../api/openapi.yaml
//go:generate go run ./genids ../../api/openapi.yaml operation_ids.gen.go
