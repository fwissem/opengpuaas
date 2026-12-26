package operator

import "github.com/fwissem/opengpuaas/internal/pools"

// The judge of the GPUPoolClasses is in internal/pools: the portal asks the
// same one before it writes. These are its names in this package.
type (
	UsedPoolName       = pools.UsedPoolName
	PublishedCards     = pools.PublishedCards
	PoolReadiness      = pools.PoolReadiness
	PoolClassInput     = pools.PoolClassInput
	PoolClassVerdict   = pools.PoolClassVerdict
	PoolClassJudgement = pools.PoolClassJudgement
)

const (
	AnnotationUsedPoolNames = pools.AnnotationUsedPoolNames
	usedPoolNamesConfirmed  = pools.UsedPoolNamesConfirmed
	maxUsedPoolNames        = pools.MaxUsedPoolNames

	ReasonPoolAccepted            = pools.ReasonPoolAccepted
	ReasonPoolPreparing           = pools.ReasonPoolPreparing
	ReasonPoolBeingRemoved        = pools.ReasonPoolBeingRemoved
	ReasonPoolUnprotectedWrite    = pools.ReasonPoolUnprotectedWrite
	ReasonPoolModelChanged        = pools.ReasonPoolModelChanged
	ReasonPoolNameTaken           = pools.ReasonPoolNameTaken
	ReasonPoolNameUsedBefore      = pools.ReasonPoolNameUsedBefore
	ReasonPoolNamesExhausted      = pools.ReasonPoolNamesExhausted
	ReasonPoolNamesLost           = pools.ReasonPoolNamesLost
	ReasonPoolTooMany             = pools.ReasonPoolTooMany
	ReasonPoolNodesNotSaid        = pools.ReasonPoolNodesNotSaid
	ReasonPoolNodeTaken           = pools.ReasonPoolNodeTaken
	ReasonPoolCardsInHandMade     = pools.ReasonPoolCardsInHandMade
	ReasonPoolInstallUntrusted    = pools.ReasonPoolInstallUntrusted
	ReasonPoolWaitingForInstall   = pools.ReasonPoolWaitingForInstall
	ReasonPoolModelNotPublished   = pools.ReasonPoolModelNotPublished
	ReasonPoolModelFromTwoDrivers = pools.ReasonPoolModelFromTwoDrivers
	ReasonPoolModelNotSelectable  = pools.ReasonPoolModelNotSelectable
	ReasonPoolDriverChanged       = pools.ReasonPoolDriverChanged
	ReasonPoolCardsBeingPublished = pools.ReasonPoolCardsBeingPublished
)
