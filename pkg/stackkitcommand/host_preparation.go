package stackkitcommand

import "errors"

// ErrHostPreparation is how a Guard refuses a command before it starts while
// the installer still prepares its server. StackKits plans around what the
// server has: a plan made without Docker no longer fits when Docker appears a
// minute later. The control plane recognizes the text and waits.
var ErrHostPreparation = errors.New("the server is busy: its container runtime is still being installed")
