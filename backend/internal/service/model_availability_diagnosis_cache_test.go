//go:build unit

package service

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type countingModelAvailabilityRepo struct {
	*mockAccountRepoForPlatform
	calls atomic.Int64
	err   error
}

func (r *countingModelAvailabilityRepo) ListModelAvailabilityCandidates(
	ctx context.Context,
	groupID *int64,
	platforms []string,
	includeGrouped bool,
) ([]Account, error) {
	r.calls.Add(1)
	if r.err != nil {
		return nil, r.err
	}
	return r.mockAccountRepoForPlatform.ListModelAvailabilityCandidates(ctx, groupID, platforms, includeGrouped)
}

func newCountingModelAvailabilityRepo() (*countingModelAvailabilityRepo, int64) {
	groupID := int64(42)
	return &countingModelAvailabilityRepo{
		mockAccountRepoForPlatform: &mockAccountRepoForPlatform{
			accounts: []Account{
				{
					ID:          1,
					Platform:    PlatformOpenAI,
					Status:      StatusActive,
					Schedulable: true,
					AccountGroups: []AccountGroup{
						{GroupID: groupID},
					},
					Credentials: map[string]any{
						"model_mapping": map[string]any{"gpt-5": "gpt-5"},
					},
				},
			},
			accountsByID: map[int64]*Account{},
		},
	}, groupID
}

func TestOpenAIDiagnoseModelAvailabilityCachesRepeatedQueries(t *testing.T) {
	repo, groupID := newCountingModelAvailabilityRepo()
	svc := &OpenAIGatewayService{accountRepo: repo, cfg: testConfig()}
	ctx := context.Background()

	first := svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	require.True(t, first.HasAccountsInPool)
	require.False(t, first.HasModelSupport)

	for i := 0; i < 10; i++ {
		again := svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
		require.Equal(t, first, again)
	}
	require.Equal(t, int64(1), repo.calls.Load(), "repeated identical diagnoses must share one database query")
}

func TestOpenAIDiagnoseModelAvailabilityCacheSeparatesKeys(t *testing.T) {
	repo, groupID := newCountingModelAvailabilityRepo()
	svc := &OpenAIGatewayService{accountRepo: repo, cfg: testConfig()}
	ctx := context.Background()

	svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	require.Equal(t, int64(1), repo.calls.Load())

	// A different model must not reuse the cached result.
	svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.6-sol", PlatformOpenAI)
	require.Equal(t, int64(2), repo.calls.Load())

	// A different group must not reuse it either.
	otherGroupID := int64(43)
	svc.DiagnoseModelAvailabilityForPlatform(ctx, &otherGroupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	require.Equal(t, int64(3), repo.calls.Load())

	// A different OpenAI-compatible platform is a different candidate pool.
	svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformGrok)
	require.Equal(t, int64(4), repo.calls.Load())
}

func TestSharedPoolRecoveryCacheSeparatesPricingGroups(t *testing.T) {
	repo, first := newCountingModelAvailabilityRepo()
	second := first + 1
	cfg := testConfig()
	cfg.RunMode = config.RunModeSimple
	cfg.SimpleMode.GroupIsolation = false
	openAI := &OpenAIGatewayService{accountRepo: repo, cfg: cfg}
	gateway := &GatewayService{accountRepo: repo, cfg: cfg}
	for _, id := range []int64{first, second, first} {
		openAI.DiagnoseModelAvailabilityForPlatform(context.Background(), &id, "gpt-6.3-astra", PlatformOpenAI)
		gateway.DiagnoseModelAvailabilityForPlatform(context.Background(), &id, "gpt-6.3-astra", PlatformOpenAI)
	}
	require.Equal(t, int64(4), repo.calls.Load())
}

func TestOpenAIDiagnoseModelAvailabilityCacheRefreshesAfterTTL(t *testing.T) {
	repo, groupID := newCountingModelAvailabilityRepo()
	svc := &OpenAIGatewayService{accountRepo: repo, cfg: testConfig()}
	svc.modelAvailabilityDiagCache.ttl = 5 * time.Millisecond
	ctx := context.Background()

	svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	require.Equal(t, int64(1), repo.calls.Load())

	time.Sleep(20 * time.Millisecond)

	svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	require.Equal(t, int64(2), repo.calls.Load(), "an expired entry must be refreshed from the database")
}

func TestOpenAIDiagnoseModelAvailabilityCacheSingleflight(t *testing.T) {
	repo, groupID := newCountingModelAvailabilityRepo()
	svc := &OpenAIGatewayService{accountRepo: repo, cfg: testConfig()}
	ctx := context.Background()

	const workers = 32
	start := make(chan struct{})
	results := make([]ModelAvailabilityDiagnosis, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(index int) {
			defer wg.Done()
			<-start
			results[index] = svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
		}(i)
	}
	close(start)
	wg.Wait()

	require.Equal(t, int64(1), repo.calls.Load(), "concurrent identical diagnoses must collapse into one query")
	for _, result := range results {
		require.True(t, result.HasAccountsInPool)
		require.False(t, result.HasModelSupport)
	}
}

func TestOpenAIDiagnoseModelAvailabilityLookupFailureIsNotCached(t *testing.T) {
	repo, groupID := newCountingModelAvailabilityRepo()
	svc := &OpenAIGatewayService{accountRepo: repo, cfg: testConfig()}
	ctx := context.Background()

	repo.err = errors.New("accounts query failed")
	fallback := svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	require.True(t, fallback.HasAccountsInPool, "lookup failure must keep the caller on 503")
	require.True(t, fallback.HasModelSupport)
	require.Equal(t, int64(1), repo.calls.Load())

	repo.err = nil
	recovered := svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	require.True(t, recovered.HasAccountsInPool)
	require.False(t, recovered.HasModelSupport, "the next request must retry the database instead of reusing the failure")
	require.Equal(t, int64(2), repo.calls.Load())
}

func TestModelAvailabilityDiagnosisCacheBoundsEntries(t *testing.T) {
	cache := &modelAvailabilityDiagnosisCache{}
	now := time.Now()
	for i := 0; i < modelAvailabilityDiagnosisCacheMaxEntries+16; i++ {
		cache.setSnapshot(modelAvailabilityDiagnosisCacheKey{
			platform: PlatformOpenAI,
			model:    "model-" + strconv.Itoa(i),
		}, modelAvailabilityDiagnosisSnapshot{
			diagnosis: ModelAvailabilityDiagnosis{HasAccountsInPool: true},
		}, now)
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	require.Len(t, cache.entries, modelAvailabilityDiagnosisCacheMaxEntries,
		"attacker-controlled model names must not grow the diagnosis cache without bound")
}

func TestGatewayDiagnoseModelAvailabilityCachesAndSeparatesContexts(t *testing.T) {
	repo, groupID := newCountingModelAvailabilityRepo()
	svc := &GatewayService{accountRepo: repo, cfg: testConfig()}
	ctx := context.Background()

	svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	svc.DiagnoseModelAvailabilityForPlatform(ctx, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	require.Equal(t, int64(1), repo.calls.Load(), "generic gateway diagnoses must be cached too")

	// The generic support check reads request-scoped inputs; a different
	// thinking setting must not reuse the entry.
	withThinking := WithThinkingEnabled(ctx, true, false)
	svc.DiagnoseModelAvailabilityForPlatform(withThinking, &groupID, "gpt-5.1-codex-mini", PlatformOpenAI)
	require.Equal(t, int64(2), repo.calls.Load())
}

func TestRecoveryEligibilityUsesRequestPricingOnCacheHits(t *testing.T) {
	for _, first := range []float64{0.5, 1.5} {
		repo, group := newCountingModelAvailabilityRepo()
		rate := 1.0
		repo.accounts[0].RateMultiplier = &rate
		until := time.Now().Add(time.Minute)
		repo.accounts[0].RateLimitResetAt = &until
		openai := &OpenAIGatewayService{accountRepo: repo, cfg: testConfig()}
		gateway := &GatewayService{accountRepo: repo, cfg: testConfig()}
		for _, threshold := range []float64{first, 2 - first, first} {
			ctx := context.WithValue(context.Background(), openAIProfitControlGateCtxKey{}, &openAIProfitControlGate{groupID: group, platform: PlatformOpenAI, threshold: threshold})
			for _, diag := range []ModelAvailabilityDiagnosis{
				openai.DiagnoseModelAvailabilityForPlatform(ctx, &group, "gpt-5", PlatformOpenAI),
				gateway.DiagnoseModelAvailabilityForPlatform(ctx, &group, "gpt-5", PlatformOpenAI),
			} {
				require.True(t, diag.HasModelSupport)
				if threshold < rate {
					require.Empty(t, diag.RecoveryAccountIDs)
					require.Zero(t, diag.RetryAfterSeconds)
				} else {
					require.Equal(t, []int64{1}, diag.RecoveryAccountIDs)
					require.Positive(t, diag.RetryAfterSeconds)
				}
			}
		}
		require.Equal(t, int64(2), repo.calls.Load(), "one pool lookup per gateway")
	}
}

func TestRecoveryTransientCooldownOnlyUsesEligibleAccountsOnCacheHits(t *testing.T) {
	repo, group := newCountingModelAvailabilityRepo()
	cheap, expensive := 0.5, 1.5
	repo.accounts[0].RateMultiplier = &cheap
	other := repo.accounts[0]
	other.ID = 2
	other.RateMultiplier = &expensive
	repo.accounts = append(repo.accounts, other)
	svc := &OpenAIGatewayService{accountRepo: repo, cfg: testConfig()}
	diagnose := func(threshold float64) ModelAvailabilityDiagnosis {
		ctx := context.WithValue(context.Background(), openAIProfitControlGateCtxKey{}, &openAIProfitControlGate{
			groupID: group, platform: PlatformOpenAI, threshold: threshold,
		})
		return svc.DiagnoseModelAvailabilityForPlatform(ctx, &group, "gpt-5", PlatformOpenAI)
	}
	require.Zero(t, diagnose(1).RetryAfterSeconds)
	now := time.Now()
	for i := 0; i < 2; i++ {
		svc.recordOpenAIAccountModelTransientFailure(&repo.accounts[0], "gpt-5", now)
	}

	limited := diagnose(1)
	require.Equal(t, []int64{1}, limited.RecoveryAccountIDs)
	require.InDelta(t, 10, limited.RetryAfterSeconds, 2)
	unlimited := diagnose(2)
	require.ElementsMatch(t, []int64{1, 2}, unlimited.RecoveryAccountIDs)
	require.Zero(t, unlimited.RetryAfterSeconds)

	svc.clearOpenAIAccountModelTransientState(1, "gpt-5")
	require.Zero(t, diagnose(1).RetryAfterSeconds)
	require.Equal(t, int64(1), repo.calls.Load())
}
