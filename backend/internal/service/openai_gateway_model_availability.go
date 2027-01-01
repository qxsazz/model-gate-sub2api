package service

import (
	"context"
	"strings"
	"time"
)

// DiagnoseModelAvailabilityForPlatform reports whether the requested model
// is configured to be served by any persistently eligible OpenAI-compatible
// account in the group for the given platform (e.g. PlatformOpenAI,
// PlatformGrok). The platform scopes the candidate pool so distinct
// OpenAI-compatible platforms do not cross-contaminate diagnosis results.
// The query bypasses scheduler snapshots and ignores transient runtime state.
//
// Safe to call on the error path: returns {true,true} on any internal
// failure or when the inputs preclude meaningful diagnosis (empty model,
// nil service), so callers stay on the 503 fallback branch.
func (s *OpenAIGatewayService) DiagnoseModelAvailabilityForPlatform(
	ctx context.Context,
	groupID *int64,
	requestedModel string,
	platform string,
) ModelAvailabilityDiagnosis {
	if s == nil {
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}
	if s.accountRepo == nil {
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}

	poolActive := openAICompositePoolActive(ctx)
	var platforms []string
	cachePlatform := NormalizeOpenAICompatiblePlatform(platform)
	if poolActive {
		platforms = activeCompositePoolPlatformsForDiagnosis(ctx)
		if len(platforms) == 0 {
			return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
		}
		cachePlatform = "pool:" + strings.Join(platforms, ",")
	} else {
		platforms = []string{cachePlatform}
	}

	queryGroupID := groupID
	includeGrouped := false
	if s.cfg.UsesSharedSimpleModePool() {
		queryGroupID = nil
		includeGrouped = true
	}
	key := modelAvailabilityDiagnosisCacheKey{
		platform:   cachePlatform,
		model:      requestedModel,
		noGroup:    groupID == nil,
		grouped:    includeGrouped,
		contextKey: modelAvailabilityDiagnosisContextKey(ctx),
	}
	// Shared pools still apply pricing and recovery rules for the requested group.
	if groupID != nil {
		key.groupID = *groupID
	}
	snapshot := s.modelAvailabilityDiagCache.getOrLoadSnapshot(key, func() (modelAvailabilityDiagnosisSnapshot, bool) {
		accounts, err := s.accountRepo.ListModelAvailabilityCandidates(
			ctx,
			queryGroupID,
			platforms,
			includeGrouped,
		)
		if err != nil {
			// Conservative fallback so the caller keeps returning 503; we do
			// not want a transient lookup failure to flip into 404
			// model_not_found. Do not cache the failure: the next request
			// retries.
			return modelAvailabilityDiagnosisSnapshot{
				diagnosis: ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true},
			}, false
		}

		diag := ModelAvailabilityDiagnosis{}
		supporting := make([]cachedModelAvailabilityAccountCooldown, 0, len(accounts))
		now := time.Now()
		for i := range accounts {
			diag.HasAccountsInPool = true
			if isRetiredOpenAISubscriptionModel(&accounts[i], resolveOpenAIAccountUpstreamModelForRequest(&accounts[i], requestedModel, false)) {
				diag.HasRetiredSubscriptionModel = true
			}
			supported := false
			if poolActive {
				supported = openAISchedulingModelSupported(ctx, &accounts[i], requestedModel, false)
			} else {
				supported = accounts[i].IsModelSupported(requestedModel)
			}
			if supported {
				diag.HasModelSupport = true
				if !accountCanRecoverCapacity(&accounts[i]) {
					continue
				}
				candidate := modelAvailabilityCandidate(ctx, &accounts[i], requestedModel, now)
				canonicalModel := canonicalOpenAIAccountSchedulingModel(&accounts[i], requestedModel)
				candidate.transientModelKey = openAIAccountModelTransientModel(canonicalModel)
				supporting = append(supporting, candidate)
			}
		}
		return modelAvailabilityDiagnosisSnapshot{
			diagnosis:          diag,
			supportingAccounts: supporting,
			liveCooldowns:      true,
		}, true
	})
	// Evaluate persisted and in-memory transient cooldowns live on every call so
	// short 10s/45s transient blocks and recordSuccess() recoveries are reflected
	// immediately instead of freezing for the 5s DB diagnosis cache TTL.
	if len(snapshot.supportingAccounts) == 0 || s.checkChannelPricingRestriction(ctx, groupID, requestedModel) {
		return snapshot.diagnosis
	}
	return snapshot.resolve(s.withOpenAIProfitControlGate(ctx, groupID), time.Now(), DownstreamRetryAfterMaxSeconds(s.cfg), s.openAIAccountModelTransientRemainingByKey)
}
