package web

import _ "embed"

// WorkerJS holds the compiled self-contained ES module Web Worker bundle.
//
//go:embed dist/worker.js
var WorkerJS []byte
