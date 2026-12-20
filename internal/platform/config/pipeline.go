package config

// Pipeline configures the pipeline module (internal/pipeline; BE-286: the
// company's follow-up records of club events). It has no setting: the
// limits are code constants (pipeline.MaxNextStep, MaxNote) and the
// retention periods live in retention_policies. Only tickets of the
// pipeline module edit this file and the "# --- pipeline ---" block of
// .env.example (BE-001 R7).
type Pipeline struct{}
