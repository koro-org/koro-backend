// Package arch holds the architecture tests of the module boundaries
// (docs/design/01 §5, 05 §2.4, §5.5; BE-004). It has no production code:
// the rules live in arch_test.go and run with make test.
//
//   - TestArch_LayerImports: a module imports only lower layers (01 §5.1);
//     platform and authz import no feature module; authztest is test-only.
//   - TestArch_TalentImportBan: only discovery, kvkk and cmd import talent (01 §5.4).
//   - TestArch_ForeignStoreBan: no module references another module's Store,
//     NewGormStore or NewMemStore (05 §2.4-1).
//   - TestArch_ScopeOrgRequired: every store_gorm.go method applies ScopeOrg
//     or documents "cross-org:" (05 §5.5).
//   - TestSyncWritesAreAllowed: synchronous cross-module writes are only the
//     ones of sync_writes.txt, the machine-readable 01 §6.3 (05 §2.4-3, 06 H-2).
//   - TestArch_GormParenParams: no GORM SQL string has a parameter directly
//     after "(" (06 H-30; BE-006).
//   - TestArch_TsStampsFromDatabase: created_at and updated_at of a [ts]
//     table (a koro_touch_updated_at trigger in db/migrations) come from the
//     database clock alone: GORM models map them read only and no raw
//     INSERT names them; writableStamps lists the reasoned exceptions
//     (02 §0.1; BE-064, BE-069).
//   - TestArch_ReauthFailureAudited: the error of a re-authentication proof
//     check (a module's Reauth port, identity's own verify) returns through
//     audit.ReauthFailed, so a refused proof is the R operation's denied
//     record; a module that registers an R operation (op.Meta Reauth)
//     checks its proof that way; reauthDirect lists the reasoned exceptions
//     (03 §6.2; BE-074, BE-075).
//   - TestArch_ProofHeldByTheWrite: an R operation writes through the proof
//     it was given (audit.Proven's WithTx, audit.DoProven; identity's
//     whileProven), which is checked again in that transaction, and opens no
//     other one; provenDirect lists the reasoned exceptions (03 §6.2;
//     BE-269, BE-277). The rule reads one function at a time and follows the
//     proof by its name, so it does not see: a transaction opened under
//     another name than Tx.WithTx, idempotency.Do or inTx (a TxManager in a
//     local variable, a module helper that takes no proof); a store write
//     outside any transaction; a branch that writes without the proof where
//     another branch uses it; what an AfterCommit hook or a worker writes.
//     audittest.ReauthCase in the module's tests (the account changes before
//     the write) is the check of those: every new R operation gets its case.
//   - TestArch_NoProofIsListed: only identity makes an audit.Proven
//     (audit.NewProven); a step without R that writes through an R
//     operation's helper (audit.NoProof) is listed in noProofSteps with the
//     reason (BE-277).
//   - TestArch_PlatformHelpersNotCopied: a module does not declare its own
//     copy of a shared helper (httpx.CheckIfMatch/ETag/ParseID/OptID/IDStr,
//     op.Register, problem.Field, db.LockIf/UTCPtr/Nullable,
//     authz.OrgResource, textx.TrimSlug) nor of a shared test double
//     (audittest.Recorder, dbtest.SpyTx/TxOf, problemtest.WantErr/
//     WantProblem/StatusCode, audittest.RowOf); no module is exempt
//     (BE-111; consent since BE-114).
//   - TestArch_BatchLoopsUseDB: a job or retention sweep that works in
//     batches, one transaction each, calls db.Batches instead of its own
//     loop (BE-112; no file is exempt since BE-114).
//   - TestArch_OutboundClients: an outbound HTTP client is built by
//     platform/httpclient, which follows no redirect (a provider's key would
//     go along); an SDK's client constructor is given one. clientExceptions
//     lists the reasoned exceptions. An SDK not in sdkClients is not seen:
//     add it with its adapter (ASVS 15.3.2; BE-303).
//
// A module's <module>test package (audit/audittest) may import its module.
//
// Every rule also runs on testdata/violations, a miniature tree that breaks
// it, so a rule that silently stops matching fails its own test.
package arch
