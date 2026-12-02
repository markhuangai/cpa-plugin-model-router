package main

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const compatibleFamily = "openai-compatible"

type catalogModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func isCompatibleProvider(provider string) bool {
	return provider == "openai-compatibility" || strings.HasPrefix(provider, compatibleFamily+"-")
}

func providerTargetLabel(provider, model string) string {
	if provider == "openai-compatibility" {
		provider = compatibleFamily
	} else if name, found := strings.CutPrefix(provider, compatibleFamily+"-"); found {
		provider = compatibleFamily + "/" + name
	}
	return provider + "/" + model
}

func hostModelCatalog() ([]catalogModel, error) {
	data, err := callHost(pluginabi.MethodHostAuthModels, pluginapi.HostAuthModelsRequest{})
	if err != nil {
		return nil, err
	}
	var inventory pluginapi.HostAuthModelsResponse
	if err := json.Unmarshal(data, &inventory); err != nil {
		return nil, err
	}
	return registeredModels(inventory), nil
}

func registeredModels(inventory pluginapi.HostAuthModelsResponse) []catalogModel {
	models := make([]catalogModel, 0)
	seen := make(map[catalogModel]bool)
	for _, credential := range inventory.Credentials {
		provider := routeKey(credential.Provider)
		if provider == "" || provider == pluginID {
			continue
		}
		for _, model := range credential.Models {
			item := catalogModel{Provider: provider, Model: strings.TrimSpace(model)}
			if item.Model != "" && !seen[item] {
				models = append(models, item)
				seen[item] = true
			}
		}
	}
	slices.SortFunc(models, func(a, b catalogModel) int {
		if model := strings.Compare(a.Model, b.Model); model != 0 {
			return model
		}
		return strings.Compare(a.Provider, b.Provider)
	})
	return models
}

func compatibleProviders(models []catalogModel, model string) []string {
	model, _, _ = splitThinkingSuffix(model)
	providers := make([]string, 0)
	for _, item := range models {
		if item.Model == model && isCompatibleProvider(item.Provider) {
			providers = append(providers, item.Provider)
		}
	}
	slices.Sort(providers)
	return slices.Compact(providers)
}
