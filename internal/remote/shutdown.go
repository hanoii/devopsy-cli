package remote

// ShutdownStepFlag is the hidden flag the server's shutdown units run as the deploy user: stop
// at the system's shutdown, before Docker stops; start after each start of Docker.
const ShutdownStepFlag = "--shutdown-step"
