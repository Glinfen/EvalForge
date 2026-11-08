package queue

import (
	"github.com/riverqueue/river"
	"time"
)

func AdmissionWait() error { return river.JobSnooze(5 * time.Second) }
