package domainevent

import "uuid"

// Topics of the parties module (01 §6.2). Owner: parties tickets.
const (
	TopicPayeeBankAccountSubmitted = "payee_bank_account.submitted"
	TopicPayeeBankAccountApproved  = "payee_bank_account.approved"
	TopicPayeeBankAccountRejected  = "payee_bank_account.rejected"
	TopicPayeeBankAccountRevoked   = "payee_bank_account.revoked"
	TopicPayeeDeactivated          = "payee.deactivated"
	TopicPayeeReactivated          = "payee.reactivated"
)

var _ = register(
	spec("parties", Outbox, PayeeBankAccountSubmitted{}),
	spec("parties", Outbox, PayeeBankAccountApproved{}),
	spec("parties", AfterCommit, PayeeBankAccountRejected{}),
	spec("parties", Outbox, PayeeBankAccountRevoked{}),
	spec("parties", Outbox, PayeeDeactivated{}),
	spec("parties", Outbox, PayeeReactivated{}),
)

// PayeeBankAccountSubmitted: finance admins see "awaiting approval". The
// IBAN never enters the event.
type PayeeBankAccountSubmitted struct {
	BankAccountID uuid.UUID `json:"bank_account_id"`
	PayeeID       uuid.UUID `json:"payee_id"`
	Stage         string    `json:"stage"`
}

// Topic implements Payload.
func (PayeeBankAccountSubmitted) Topic() string { return TopicPayeeBankAccountSubmitted }

// PayeeBankAccountApproved: security notification to the payee org admins
// and every finance admin (parties); the buyers whose open orders are paid
// directly to the payee are told to use the current account (orders).
type PayeeBankAccountApproved struct {
	BankAccountID uuid.UUID `json:"bank_account_id"`
	PayeeID       uuid.UUID `json:"payee_id"`
}

// Topic implements Payload.
func (PayeeBankAccountApproved) Topic() string { return TopicPayeeBankAccountApproved }

// PayeeBankAccountRejected: the submitter is notified.
type PayeeBankAccountRejected struct {
	BankAccountID uuid.UUID `json:"bank_account_id"`
	PayeeID       uuid.UUID `json:"payee_id"`
}

// Topic implements Payload.
func (PayeeBankAccountRejected) Topic() string { return TopicPayeeBankAccountRejected }

// PayeeBankAccountRevoked: the approved account of a payee is no longer
// paid. The payee org's admins and every finance admin are notified
// (parties), and the buyers whose open orders are paid directly to the
// payee are told not to use it (orders). Neither the account nor the reason
// enters the event.
type PayeeBankAccountRevoked struct {
	BankAccountID uuid.UUID `json:"bank_account_id"`
	PayeeID       uuid.UUID `json:"payee_id"`
}

// Topic implements Payload.
func (PayeeBankAccountRevoked) Topic() string { return TopicPayeeBankAccountRevoked }

// PayeeDeactivated: an active payee was suspended or closed, so nobody pays
// it now; the buyers whose open orders are paid directly to it are told
// (orders).
type PayeeDeactivated struct {
	PayeeID uuid.UUID `json:"payee_id"`
}

// Topic implements Payload.
func (PayeeDeactivated) Topic() string { return TopicPayeeDeactivated }

// PayeeReactivated: a suspended payee is active again; the buyers whose open
// orders are paid directly to it are told that they can pay (orders).
type PayeeReactivated struct {
	PayeeID uuid.UUID `json:"payee_id"`
}

// Topic implements Payload.
func (PayeeReactivated) Topic() string { return TopicPayeeReactivated }
