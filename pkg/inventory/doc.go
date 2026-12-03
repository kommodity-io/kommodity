//go:generate go run github.com/swaggo/swag/v2/cmd/swag@latest init -g ./doc.go -o ../../openapi/inventory --outputTypes "json,yaml" --parseDependency --parseInternal

// Package inventory provides the Cluster Inventory API, a machine-facing
// endpoint that exposes non-secret public facts about every cluster in the
// fleet (name, apiserver URL, apiserver CA, OIDC audience, Kubernetes
// version) so platform services can discover clusters without maintaining
// their own lists.
//
// @title       Kommodity Cluster Inventory API
// @version     0.1.0
// @description Cluster inventory endpoints for platform services.
// @schemes     https
// @BasePath    /
package inventory
