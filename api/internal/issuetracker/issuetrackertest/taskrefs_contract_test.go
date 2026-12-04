package issuetrackertest

import (
	"testing"

	"github.com/vtmocanu/uzi/api/internal/issuetracker"
)

func TestMemoryTaskRefsMeetTheContract(t *testing.T) {
	RunTaskRefsContract(t, func(*testing.T) issuetracker.TaskRefs { return issuetracker.NewMemoryTaskRefs() })
}
