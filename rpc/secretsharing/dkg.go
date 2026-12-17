package secretsharing

// DKG phases reported by [ContractReader.GetDKG] and [DKGPhaseChangedEvent].
const (
	DKGPhaseNone          = 0
	DKGPhaseKeys          = 1
	DKGPhaseDeals         = 2
	DKGPhaseResponses     = 3
	DKGPhaseConfirmations = 4
	DKGPhaseActive        = 5
)
