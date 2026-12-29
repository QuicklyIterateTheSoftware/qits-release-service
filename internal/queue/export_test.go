package queue

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/system"
)

// UsesOf is r's kept leases, read when due.
func UsesOf(r *Reader) []system.Use { return r.uses(context.Background()) }

// EndedSteps is the read of the ended steps.
var EndedSteps = endedSteps
