package main

import (
	"strings"

	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/logger"
)

// reportProviderReserve logs a low provider reserve and its recovery. A low
// reserve also reaches error reporting, so it is seen before the last provider
// fills up.
func reportProviderReserve(log *logger.Logger) func(providercontrol.ProviderReserve, bool) {
	return func(reserve providercontrol.ProviderReserve, recovered bool) {
		available := strings.Join(reserve.Available, ",")
		if recovered {
			if log != nil {
				log.Info("managed_provider_reserve_recovered", "offering", reserve.OfferingID, "available", available, "missing", reserve.Summary())
			}
			return
		}
		if log != nil {
			log.Error("managed_provider_reserve_low", "offering", reserve.OfferingID, "available", available, "missing", reserve.Summary(),
				"minimum", providercontrol.MinimumAvailableProviders)
		}
		captureProviderReserveLow(reserve.OfferingID, available, reserve.Summary())
	}
}
