package store

// WaitOnNode is the wait_on of a step whose node refused or failed to start
// its command (qits-4386). A step that waits for anything else has none.
const WaitOnNode = "NODE"
