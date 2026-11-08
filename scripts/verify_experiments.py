"""TASK-05 reuses the isolated database and ownership-checked cleanup harness."""
from verify_catalog import main

if __name__ == "__main__":
    main(task="05", packages=["./cmd/api", "./cmd/worker", "./internal/domain", "./internal/store",
                              "./internal/service", "./internal/api", "./internal/queue", "./internal/runner"],
         required_tests={"TestHTTPExperimentAtomicityAndReplay", "TestHTTPExperimentRollback",
                         "TestHTTPExperimentFakeLifecycleAndRetry", "TestExperimentConcurrentRetryAndCompletionRollback",
                         "TestExperimentStablePagesAndFrozenPlan", "TestExperimentCancellationRollbackAndRace",
                         "TestExperimentPreparedAndRealGates"})
