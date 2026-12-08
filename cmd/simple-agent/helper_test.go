package main

import "simple-agent/internal/providers"

func providersSelectionForTest() providers.Selection {
	return providers.Selection{ProviderID: "paperhub", Model: "deepseek-v4.1-flash"}
}
