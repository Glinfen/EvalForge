package queue

// The database owns all inputs. Jobs carry no prompt, provider configuration,
// credentials, or delivery-dependent business ordinal.
type ExecuteAttemptArgs struct {
	AttemptID string `json:"attempt_id"`
}

func (ExecuteAttemptArgs) Kind() string { return "execute_attempt_v1" }

type ExecuteAttemptV2Args struct {
	AttemptID string `json:"attempt_id"`
}

func (ExecuteAttemptV2Args) Kind() string { return "execute_attempt_v2" }
