package main

import (
	"os"
	"testing"
)

// Lists the models of a real Apteva Models service.
//
//	RUN_APTEVA_MODELS_LIVE=1 APTEVA_MODELS_API_KEY=… APTEVA_MODELS_BASE_URL=… go test -run TestAptevaModelsLiveModelList
func TestAptevaModelsLiveModelList(t *testing.T) {
	if os.Getenv("RUN_APTEVA_MODELS_LIVE") != "1" {
		t.Skip("set RUN_APTEVA_MODELS_LIVE=1 with APTEVA_MODELS_API_KEY (and APTEVA_MODELS_BASE_URL) to run")
	}
	models, err := FetchModelsAt(aptevaModelsProviderKey, os.Getenv(aptevaModelsKeyEnv), aptevaModelsBaseURL(runtimeTemplateSources{}), true)
	if err != nil || len(models) == 0 {
		t.Fatalf("models=%v err=%v", models, err)
	}
	found := false
	for _, m := range models {
		found = found || m.ID == aptevaModelsDefaultModel
	}
	t.Logf("%d models; default model listed: %v", len(models), found)
	if !found {
		t.Fatalf("%s is not in the list", aptevaModelsDefaultModel)
	}
}
