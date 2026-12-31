package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/ratelimit"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/cosmicforge-fintech/cufs/internal/webhook"
)

type Service struct {
	Finance             store.Financial
	Auth                identity.Verifier // checks bearer tokens; nil outside a developer's computer
	Accounts            store.Accounts
	Limit               ratelimit.Limiter
	Log                 *slog.Logger
	Metrics             *telemetry.Metrics
	Origin, Environment string
	// CheckoutOrigin is where the hosted checkout page runs. Its requests carry no cookies. Empty: the console's origin.
	CheckoutOrigin string
	// APIOrigin is this API's own public address. Empty: apps cannot offer "Sign in with CosmicForge".
	APIOrigin string
	// StaffOrigin is where CosmicForge's own staff work. Empty: the console's origin.
	StaffOrigin string
	Checks      []Check
	// PerShop is how many requests of one shop may be at work at once. Zero: as many as come.
	PerShop int
	turns   *turns
}
type principalKey struct{}
type ridKey struct{}
type problem struct {
	Code      string `json:"code"`
	RequestID string `json:"request_id"`
	// Item is the number of the payout in a batch that is the problem, starting at 1.
	Item int `json:"item,omitempty"`
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, r *http.Request, status int, code string) {
	id, _ := r.Context().Value(ridKey{}).(string)
	item := 0
	if x, ok := w.(withItem); ok {
		item = x.item
	}
	write(w, status, problem{Code: code, RequestID: id, Item: item})
}
func principal(r *http.Request) identity.Principal {
	p, _ := r.Context().Value(principalKey{}).(identity.Principal)
	return p
}
func (s Service) Handler() http.Handler {
	s.turns = newTurns(s.PerShop)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, r *http.Request) { write(w, 200, map[string]string{"status": "alive"}) })
	mux.HandleFunc("GET /health/ready", s.ready)
	mux.HandleFunc("GET /v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, map[string]any{"mode": "sandbox", "live_enabled": false, "deployment": s.Environment, "implemented": []string{"economic_intent", "sandbox_payment_confirmation", "maker_checker_request", "synthetic_balance", "applications", "customer_references", "settlement_accounts", "sandbox_settlement", "sandbox_disputes", "api_keys", "checkout_sessions", "webhooks", "sandbox_scenarios", "recipients", "sandbox_bank_directory", "payouts", "sandbox_refund_execution", "sandbox_transfer_execution", "saved_cards", "split_payments", "ledger_corrections", "ledger_periods", "plans", "limits", "approval_rules", "mandates", "risk_checks", "bank_statements", "event_receipt", "financial_accounts", "currency_list", "connected_apps", "app_events", "staff_cases", "consents", "customer_data_requests", "legal_holds", "own_data", "proofs"}, "blocked": []string{"regulated_execution", "provider_callbacks", "refund_execution", "transfer_execution", "settlement_execution", "real_card_data", "actual_kyc", "live_keys"}})
	})
	mux.HandleFunc("GET /v1/openapi.json", openAPI)
	mux.HandleFunc("GET /v1/me/merchants", s.myMerchants)
	mux.HandleFunc("POST /v1/auth/sign-in", s.signIn)
	mux.HandleFunc("POST /v1/auth/sign-out", s.signOut)
	mux.HandleFunc("GET /v1/auth/session", s.whoAmI)
	mux.HandleFunc("POST /v1/auth/password", s.setPassword)
	mux.HandleFunc("POST /v1/auth/forgot-password", s.forgotPassword)
	mux.HandleFunc("POST /v1/auth/sign-up", s.signUp)
	mux.HandleFunc("POST /v1/auth/confirm", s.confirmSignUp)
	mux.HandleFunc("POST /v1/auth/second-step", s.finishSignIn)
	mux.HandleFunc("POST /v1/auth/second-step/again", s.sendCodeAgain)
	mux.HandleFunc("POST /v1/me/second-step/begin", s.beginConfirm)
	mux.HandleFunc("POST /v1/me/second-step", s.finishConfirm)
	mux.HandleFunc("POST /v1/auth/invitation", s.openInvitation)
	mux.HandleFunc("POST /v1/auth/join", s.acceptInvitation)
	mux.HandleFunc("GET /v1/me/security", s.security)
	mux.HandleFunc("GET /v1/me/sessions", s.sessions)
	mux.HandleFunc("POST /v1/me/sessions/close-others", s.closeOthers)
	mux.HandleFunc("POST /v1/me/authenticator/start", s.startAuthenticator)
	mux.HandleFunc("POST /v1/me/authenticator", s.confirmAuthenticator)
	mux.HandleFunc("POST /v1/me/authenticator/remove", s.removeAuthenticator)
	mux.HandleFunc("POST /v1/me/backup-codes", s.newBackupCodes)
	mux.HandleFunc("GET /v1/me/notifications", s.notifications)
	mux.HandleFunc("POST /v1/me/notifications/read", s.markRead)
	mux.HandleFunc("GET /v1/me/notification-settings", s.settings)
	mux.HandleFunc("POST /v1/me/notification-settings", s.changeSetting)
	// Sign in with CosmicForge, as OpenID Connect describes it, and the passes of CosmicForge's own apps.
	mux.HandleFunc("GET /.well-known/openid-configuration", s.signInDescription)
	mux.HandleFunc("GET /v1/oauth/keys", s.identityKeys)
	mux.HandleFunc("GET /v1/oauth/authorise", s.signInRequest)
	mux.HandleFunc("POST /v1/oauth/authorise", s.answerSignIn)
	mux.HandleFunc("POST /v1/oauth/token", s.appPass)
	mux.HandleFunc("POST /v1/oauth/revoke", s.endAppPass)
	mux.HandleFunc("GET /v1/oauth/userinfo", s.passHolder)
	mux.HandleFunc("GET /v1/me/apps", s.myApps)
	mux.HandleFunc("POST /v1/me/apps/{app}/disconnect", s.disconnectApp)
	mux.HandleFunc("POST /v1/me/data", s.myData)
	mux.HandleFunc("POST /v1/me/email", s.changeEmail)
	mux.HandleFunc("POST /v1/me/email/confirm", s.confirmEmail)
	mux.HandleFunc("POST /v1/me/close", s.closeAccount)
	// CosmicForge's own staff. A session of a shop opens nothing here.
	mux.HandleFunc("GET /v1/staff/me", s.staff(s.staffMe))
	mux.HandleFunc("GET /v1/staff/cases", s.staff(s.staffCases))
	mux.HandleFunc("GET /v1/staff/cases/{shop}/{id}", s.staff(s.staffCase))
	mux.HandleFunc("POST /v1/staff/cases/{shop}/{id}/{action}", s.staff(s.staffCaseAct))
	mux.HandleFunc("GET /v1/staff/signals", s.staff(s.staffSignals))
	mux.HandleFunc("POST /v1/staff/signals/{id}/{action}", s.staff(s.staffSignalAct))
	mux.HandleFunc("GET /v1/staff/people", s.staff(s.staffPeople))
	mux.HandleFunc("POST /v1/staff/people", s.staff(s.putStaff))
	mux.HandleFunc("POST /v1/staff/people/{id}/stop", s.staff(s.stopStaff))
	mux.HandleFunc("GET /v1/staff/emergency-access", s.staff(s.emergencies))
	mux.HandleFunc("POST /v1/staff/emergency-access", s.staff(s.giveEmergency))
	mux.HandleFunc("POST /v1/staff/emergency-access/{id}/end", s.staff(s.endEmergency))
	mux.HandleFunc("POST /v1/staff/emergency-access/{id}/review", s.staff(s.reviewEmergency))
	mux.HandleFunc("GET /v1/staff/providers", s.staff(s.staffProviders))
	mux.HandleFunc("GET /v1/staff/provider-messages", s.staff(s.staffMessages))
	mux.HandleFunc("POST /v1/staff/provider-messages/{id}/retry", s.staff(s.staffRetryMessage))
	mux.HandleFunc("GET /v1/staff/events/{shop}/{id}", s.staff(s.staffRecordEvents))
	mux.HandleFunc("POST /v1/staff/events/{shop}/{id}/replay", s.staff(s.staffReplay))
	mux.HandleFunc("POST /v1/providers/{provider}/webhooks", s.providerMessage)
	mux.HandleFunc("GET /v1/staff/holds", s.staff(s.holds))
	mux.HandleFunc("POST /v1/staff/holds", s.staff(s.setHold))
	mux.HandleFunc("POST /v1/staff/holds/{id}/end", s.staff(s.endHold))
	mux.HandleFunc("GET /v1/staff/proofs", s.staff(s.staffProofs))
	mux.HandleFunc("POST /v1/staff/proofs", s.staff(s.recordProof))
	mux.HandleFunc("POST /v1/staff/proofs/{id}/confirm", s.staff(s.confirmProof))
	mux.HandleFunc("POST /v1/staff/proofs/{id}/withdraw", s.staff(s.withdrawProof))
	mux.HandleFunc("GET /v1/staff/log", s.staff(s.staffLog))
	base := "/v1/merchants/{tenant}"
	mux.Handle("POST "+base+"/people", s.auth("people", s.putPerson))
	mux.Handle("GET "+base+"/people", s.auth("people", s.findPerson))
	mux.Handle("GET "+base+"/people/{id}", s.auth("people", s.person))
	mux.Handle("GET "+base+"/app-event-types", s.auth("read", s.appEventTypes))
	mux.Handle("POST "+base+"/app-events", s.auth("send_events", s.receiveAppEvent))
	mux.Handle("GET "+base+"/app-events", s.auth("read", s.appEvents))
	mux.Handle("GET "+base+"/app-outcomes", s.auth("read", s.appOutcomes))
	mux.Handle("GET "+base+"/signal-kinds", s.auth("signal", s.signalKinds))
	mux.Handle("GET "+base+"/signals", s.auth("signal", s.signals))
	mux.Handle("POST "+base+"/signals", s.auth("signal", s.reportSignal))
	mux.Handle("POST "+base+"/signals/{id}/withdraw", s.auth("signal", s.withdrawSignal))
	mux.Handle("GET "+base+"/intents", s.auth("read", s.list))
	mux.Handle("POST "+base+"/intents", s.auth("ask", s.create))
	mux.Handle("GET "+base+"/intents/{id}", s.auth("read", s.get))
	mux.Handle("GET "+base+"/intents/{id}/truth", s.auth("read", s.truth))
	mux.Handle("POST "+base+"/intents/{id}/approve", s.auth("decide", s.decide("approved")))
	mux.Handle("POST "+base+"/intents/{id}/reject", s.auth("decide", s.decide("rejected")))
	mux.Handle("POST "+base+"/intents/{id}/cancel", s.auth("read", s.cancelRequest))
	mux.Handle("POST "+base+"/intents/{id}/change", s.auth("create", s.changeRequest))
	mux.Handle("POST "+base+"/intents/{id}/simulate-confirm", s.auth("simulate", s.confirm))
	mux.Handle("POST "+base+"/intents/{id}/simulate-fail", s.auth("simulate", s.failPayment))
	mux.Handle("GET "+base+"/summary", s.auth("read", s.summary))
	mux.Handle("GET "+base+"/balances", s.auth("read", s.balance))
	mux.Handle("GET "+base+"/pricing", s.auth("read", s.pricing))
	mux.Handle("GET "+base+"/settlements", s.auth("read", s.settlements))
	mux.Handle("POST "+base+"/settlements/simulate-pay", s.auth("simulate", s.paySettlement))
	mux.Handle("GET "+base+"/settlements/{id}", s.auth("read", s.settlement))
	mux.Handle("GET "+base+"/settlements/{id}/payments", s.auth("read", s.settlementPayments))
	mux.Handle("POST "+base+"/settlements/{id}/simulate-match", s.auth("simulate", s.matchSettlement))
	mux.Handle("GET "+base+"/disputes", s.auth("read", s.disputes))
	mux.Handle("POST "+base+"/disputes/simulate-open", s.auth("simulate", s.openDispute))
	mux.Handle("GET "+base+"/disputes/{id}", s.auth("read", s.dispute))
	mux.Handle("POST "+base+"/disputes/{id}/statement", s.auth("create", s.disputeStatement))
	mux.Handle("GET "+base+"/disputes/{id}/files/{kind}", s.auth("read", s.evidenceFile))
	mux.Handle("POST "+base+"/disputes/{id}/files/{kind}", s.auth("create", s.addEvidence))
	mux.Handle("POST "+base+"/disputes/{id}/submit", s.auth("create", s.submitDispute))
	mux.Handle("POST "+base+"/disputes/{id}/accept", s.auth("approve", s.acceptDispute))
	mux.Handle("POST "+base+"/disputes/{id}/simulate-outcome", s.auth("simulate", s.decideDispute))
	mux.Handle("GET "+base+"/settlement-accounts", s.auth("read", s.banking))
	mux.Handle("POST "+base+"/settlement-accounts", s.auth("create", s.addBankAccount))
	mux.Handle("POST "+base+"/settlement-accounts/{id}/default", s.auth("create", s.requestDefault))
	mux.Handle("POST "+base+"/settlement-accounts/requests/{id}/approve", s.auth("approve", s.decideBank("approved")))
	mux.Handle("POST "+base+"/settlement-accounts/requests/{id}/reject", s.auth("approve", s.decideBank("rejected")))
	mux.Handle("GET "+base+"/team", s.auth("team", s.team))
	mux.Handle("POST "+base+"/team/invitations", s.auth("team", s.invite))
	mux.Handle("POST "+base+"/team/invitations/{id}/cancel", s.auth("team", s.cancelInvitation))
	mux.Handle("POST "+base+"/team/members/{id}/role", s.auth("team", s.changeRole))
	mux.Handle("POST "+base+"/team/members/{id}/remove", s.auth("team", s.removeMember))
	keys := base + "/applications/{app}/keys"
	mux.Handle("GET "+keys, s.auth("manage", s.listKeys))
	mux.Handle("POST "+keys, s.auth("manage", s.createKey))
	mux.Handle("POST "+keys+"/{id}/revoke", s.auth("manage", s.revokeKey))
	mux.Handle("POST "+keys+"/{id}/rotate", s.auth("manage", s.rotateKey))
	hooks := base + "/webhooks"
	mux.Handle("GET "+base+"/webhook-events", s.auth("read", s.webhookEvents))
	mux.Handle("GET "+hooks, s.auth("read", s.listEndpoints))
	mux.Handle("POST "+hooks, s.auth("manage", s.createEndpoint))
	mux.Handle("GET "+hooks+"/{id}", s.auth("read", s.getEndpoint))
	mux.Handle("POST "+hooks+"/{id}", s.auth("manage", s.updateEndpoint))
	mux.Handle("POST "+hooks+"/{id}/rotate-secret", s.auth("manage", s.rotateEndpointSecret))
	mux.Handle("POST "+hooks+"/{id}/test", s.auth("manage", s.testEndpoint))
	mux.Handle("POST "+hooks+"/{id}/replay", s.auth("manage", s.replayWebhooks))
	mux.Handle("GET "+base+"/webhook-deliveries", s.auth("read", s.deliveries))
	mux.Handle("GET "+base+"/webhook-deliveries/{id}", s.auth("read", s.delivery))
	mux.Handle("POST "+base+"/webhook-deliveries/{id}/retry", s.auth("manage", s.retryDelivery))
	mux.Handle("GET "+base+"/banks", s.auth("read", s.bankList))
	mux.Handle("POST "+base+"/banks/resolve", s.auth("create", s.resolveAccount))
	mux.Handle("GET "+base+"/recipients", s.auth("read", s.recipients))
	mux.Handle("POST "+base+"/recipients", s.auth("create", s.createRecipient))
	mux.Handle("GET "+base+"/recipients/{id}", s.auth("read", s.recipient))
	mux.Handle("POST "+base+"/recipients/{id}/disable", s.auth("create", s.disableRecipient))
	mux.Handle("GET "+base+"/payouts", s.auth("read", s.payouts))
	mux.Handle("POST "+base+"/payouts", s.auth("ask", s.createPayout))
	mux.Handle("GET "+base+"/payouts/{id}", s.auth("read", s.payout))
	mux.Handle("GET "+base+"/recipients/{id}/balance", s.auth("read", s.receiverBalance))
	mux.Handle("GET "+base+"/intents/{id}/splits", s.auth("read", s.paymentSplits))
	mux.Handle("POST "+base+"/intents/{id}/splits", s.auth("create", s.splitPayment))
	mux.Handle("GET "+base+"/plans", s.auth("read", s.plans))
	mux.Handle("POST "+base+"/plans", s.auth("create", s.createPlan))
	mux.Handle("GET "+base+"/plans/{id}", s.auth("read", s.plan))
	mux.Handle("POST "+base+"/plans/{id}/approve", s.auth("approve", s.decidePlan("approved")))
	mux.Handle("POST "+base+"/plans/{id}/reject", s.auth("approve", s.decidePlan("rejected")))
	batches := base + "/payout-batches"
	mux.Handle("GET "+batches, s.auth("read", s.payoutBatches))
	mux.Handle("POST "+batches, s.auth("create", s.createPayoutBatch))
	mux.Handle("GET "+batches+"/{id}", s.auth("read", s.payoutBatch))
	mux.Handle("POST "+batches+"/{id}/approve", s.auth("approve", s.decidePayoutBatch("approved")))
	mux.Handle("POST "+batches+"/{id}/reject", s.auth("approve", s.decidePayoutBatch("rejected")))
	mux.Handle("POST "+batches+"/{id}/cancel", s.auth("read", s.cancelPayoutBatch))
	mux.Handle("GET "+base+"/approval-rules", s.auth("read", s.approvalRules))
	mux.Handle("POST "+base+"/approval-rules", s.auth("create", s.requestApprovalRule))
	mux.Handle("POST "+base+"/approval-rules/{id}/approve", s.auth("approve", s.decideApprovalRule("approved")))
	mux.Handle("POST "+base+"/approval-rules/{id}/reject", s.auth("approve", s.decideApprovalRule("rejected")))
	mux.Handle("GET "+base+"/mandates", s.auth("read", s.mandates))
	mux.Handle("POST "+base+"/mandates", s.auth("team", s.lend))
	mux.Handle("GET "+base+"/mandates/{id}", s.auth("read", s.mandate))
	mux.Handle("POST "+base+"/mandates/{id}/revoke", s.auth("read", s.takeBack))
	mux.Handle("GET "+base+"/limits", s.auth("read", s.limits))
	mux.Handle("GET "+base+"/limits/requests", s.auth("read", s.limitRequests))
	mux.Handle("POST "+base+"/limits/requests", s.auth("create", s.requestLimit))
	mux.Handle("POST "+base+"/limits/requests/{id}/approve", s.auth("approve", s.decideLimit("approved")))
	mux.Handle("POST "+base+"/limits/requests/{id}/reject", s.auth("approve", s.decideLimit("rejected")))
	statements := base + "/bank-statements"
	mux.Handle("GET "+statements, s.auth("read", s.bankStatements))
	mux.Handle("GET "+statements+"/sample", s.auth("simulate", s.sampleBankStatement))
	mux.Handle("POST "+statements, s.auth("simulate", s.importBankStatement))
	mux.Handle("GET "+statements+"/{id}/lines", s.auth("read", s.bankLines))
	mux.Handle("POST "+statements+"/{id}/lines/{line}/match", s.auth("simulate", s.matchBankLine))
	mux.Handle("POST "+statements+"/{id}/lines/{line}/correct", s.auth("simulate", s.correctBankLine))
	mux.Handle("GET "+base+"/bank-differences", s.auth("read", s.bankDifferences))
	mux.Handle("GET "+base+"/currencies", s.auth("read", s.currencies))
	accounts := base + "/accounts"
	mux.Handle("GET "+accounts, s.auth("read", s.financialAccounts))
	mux.Handle("POST "+accounts, s.auth("create", s.openAccount))
	mux.Handle("GET "+accounts+"/{id}", s.auth("read", s.financialAccount))
	mux.Handle("POST "+accounts+"/{id}/freeze", s.auth("read", s.changeAccount("freeze")))
	mux.Handle("POST "+accounts+"/{id}/unfreeze", s.auth("create", s.changeAccount("unfreeze")))
	mux.Handle("POST "+accounts+"/{id}/close", s.auth("create", s.changeAccount("close")))
	mux.Handle("GET "+base+"/account-positions", s.auth("read", s.accountPositions))
	mux.Handle("GET "+base+"/account-changes", s.auth("read", s.accountChanges))
	mux.Handle("POST "+base+"/account-changes/{id}/approve", s.auth("approve", s.decideAccountChange("approved")))
	mux.Handle("POST "+base+"/account-changes/{id}/reject", s.auth("approve", s.decideAccountChange("rejected")))
	moves := base + "/account-moves"
	mux.Handle("GET "+moves, s.auth("read", s.accountMoves))
	mux.Handle("POST "+moves, s.auth("create", s.moveMoney("transfer")))
	mux.Handle("POST "+moves+"/simulate-funding", s.auth("simulate", s.moveMoney("funding")))
	mux.Handle("POST "+moves+"/{id}/approve", s.auth("approve", s.decideAccountMove("approved")))
	mux.Handle("POST "+moves+"/{id}/reject", s.auth("approve", s.decideAccountMove("rejected")))
	books := base + "/ledger"
	mux.Handle("GET "+books+"/accounts", s.auth("read", s.ledgerAccounts))
	mux.Handle("GET "+books+"/entries", s.auth("read", s.ledgerEntries))
	mux.Handle("GET "+books+"/export", s.auth("read", s.exportLedger))
	mux.Handle("GET "+books+"/periods", s.auth("read", s.ledgerPeriods))
	mux.Handle("POST "+books+"/periods", s.auth("approve", s.closePeriod))
	mux.Handle("GET "+books+"/requests", s.auth("read", s.ledgerRequests))
	mux.Handle("POST "+books+"/requests", s.auth("read", s.requestLedgerChange))
	mux.Handle("POST "+books+"/requests/{id}/approve", s.auth("approve", s.decideLedgerChange("approved")))
	mux.Handle("POST "+books+"/requests/{id}/reject", s.auth("approve", s.decideLedgerChange("rejected")))
	// What customers agreed to, and what the shop holds about them.
	mux.Handle("GET "+base+"/consent-purposes", s.auth("read", s.consentPurposes))
	mux.Handle("GET "+base+"/customers/{id}/consents", s.auth("read", s.consents))
	mux.Handle("POST "+base+"/customers/{id}/consents", s.auth("consent", s.giveConsent))
	mux.Handle("POST "+base+"/consents/{id}/withdraw", s.auth("consent", s.withdrawConsent))
	mux.Handle("POST "+base+"/customers/{id}/export", s.auth("privacy", s.exportCustomer))
	mux.Handle("POST "+base+"/customers/{id}/correct", s.auth("privacy", s.correctCustomer))
	mux.Handle("POST "+base+"/customers/{id}/erase", s.auth("privacy", s.eraseCustomer))
	mux.Handle("POST "+base+"/checkout-sessions/{id}/erase", s.auth("privacy", s.eraseCheckout))
	mux.Handle("GET "+base+"/proofs", s.auth("see_privacy", s.shopProofs))
	mux.Handle("GET "+base+"/privacy-requests", s.auth("see_privacy", s.privacyRequests))
	mux.Handle("GET "+base+"/cards", s.auth("read", s.savedCards))
	mux.Handle("GET "+base+"/cards/{id}", s.auth("read", s.savedCard))
	mux.Handle("POST "+base+"/cards/{id}/charge", s.auth("create", s.chargeSavedCard))
	mux.Handle("POST "+base+"/cards/{id}/remove", s.auth("create", s.removeSavedCard))
	mux.Handle("GET "+base+"/sandbox/scenarios", s.auth("read", s.scenarios))
	mux.Handle("POST "+base+"/sandbox/scenarios/{scenario}/run", s.auth("scenario", s.runScenario))
	sessions := base + "/checkout-sessions"
	mux.Handle("GET "+sessions, s.auth("read", s.checkoutSessions))
	mux.Handle("POST "+sessions, s.auth("create", s.createCheckout))
	mux.Handle("GET "+sessions+"/{id}", s.auth("read", s.checkoutSession))
	mux.Handle("POST "+sessions+"/{id}/cancel", s.auth("create", s.cancelCheckout))
	mux.Handle("POST "+sessions+"/{id}/simulate-transfer", s.auth("simulate", s.simulateTransfer))
	// The customer's side: the link's token is the only credential, and it opens one session.
	pay := "/v1/checkout/{token}"
	mux.HandleFunc("GET "+pay, s.viewCheckout)
	mux.HandleFunc("POST "+pay+"/email", s.checkoutEmail)
	mux.HandleFunc("POST "+pay+"/card", s.checkoutCard)
	mux.HandleFunc("POST "+pay+"/authorise", s.checkoutAuthorise)
	mux.HandleFunc("POST "+pay+"/transfer", s.checkoutTransfer)
	mux.HandleFunc("POST "+pay+"/simulate-transfer", s.checkoutSimulateTransfer)
	mux.HandleFunc("POST "+pay+"/back", s.checkoutBack)
	mux.HandleFunc("POST "+pay+"/cancel", s.checkoutCancel)
	for _, kind := range []string{"applications", "customers"} {
		k := kind
		mux.Handle("GET "+base+"/"+k, s.auth("read", s.registryList(k)))
		action := "manage"
		if k == "customers" {
			action = "add_customer"
		}
		mux.Handle("POST "+base+"/"+k, s.auth(action, s.registryCreate(k)))
	}
	return s.middleware(mux)
}

type statusWriter struct {
	http.ResponseWriter
	Status int
}

func (w *statusWriter) WriteHeader(n int) {
	if w.Status != 0 {
		return
	}
	w.Status = n
	w.ResponseWriter.WriteHeader(n)
}
func (w *statusWriter) Write(p []byte) (int, error) {
	if w.Status == 0 {
		w.WriteHeader(200)
	}
	return w.ResponseWriter.Write(p)
}
func (s Service) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		var bytes [16]byte
		if _, e := rand.Read(bytes[:]); e != nil {
			http.Error(w, "unavailable", 503)
			return
		}
		id := hex.EncodeToString(bytes[:])
		r = r.WithContext(context.WithValue(r.Context(), ridKey{}, id))
		largest := int64(64 << 10)
		if strings.Contains(r.URL.Path, "/disputes/") { // evidence is a file
			largest = store.MaxFile
		} else if strings.HasSuffix(r.URL.Path, "/bank-statements") || strings.HasSuffix(r.URL.Path, "/payout-batches") {
			largest = 1 << 20
		}
		r.Body = http.MaxBytesReader(w, r.Body, largest)
		w.Header().Set("X-Request-ID", id)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		if s.Environment != "local" {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			if v := recover(); v != nil {
				if sw.Status == 0 {
					fail(sw, r, 500, "internal_error")
				}
				// Runtime errors are safe to print; any other panic value may hold request data.
				reason := fmt.Sprintf("type=%T", v)
				if re, ok := v.(runtime.Error); ok {
					reason = re.Error()
				}
				s.Log.Error("handler panic", "request_id", id, "reason", reason, "stack", string(debug.Stack()))
			}
			status := sw.Status
			if status == 0 {
				status = 200
			}
			s.Metrics.Requests.Add(1)
			if status >= 500 {
				s.Metrics.Failures.Add(1)
			}
			// No URL, body, query, token, subject, or raw error text is logged.
			s.Log.Info("http", "request_id", id, "method", r.Method, "status", status, "duration_ms", time.Since(start).Milliseconds())
		}()
		origin := r.Header.Get("Origin")
		if origin != "" {
			console := origin == s.Origin && s.Origin != ""
			// The checkout page may only reach the customer's side, and never with cookies.
			page := origin == s.CheckoutOrigin && s.CheckoutOrigin != "" && strings.HasPrefix(r.URL.Path, "/v1/checkout/")
			// Staff sign in like everybody else, and then reach only what is for staff.
			staff := origin == s.StaffOrigin && s.StaffOrigin != "" && (strings.HasPrefix(r.URL.Path, "/v1/staff/") || strings.HasPrefix(r.URL.Path, "/v1/auth/") || strings.HasPrefix(r.URL.Path, "/v1/me/"))
			if !console && !page && !staff {
				fail(sw, r, 403, "origin_not_allowed")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			if console || staff {
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key")
			w.Header().Set("Access-Control-Expose-Headers", "X-Request-ID, Idempotent-Replay")
			if r.Method == "OPTIONS" {
				sw.WriteHeader(204)
				return
			}
		}
		if r.Header.Get("X-Processing-Mode") != "" && r.Header.Get("X-Processing-Mode") != "sandbox" {
			fail(sw, r, 403, "live_disabled")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		next.ServeHTTP(sw, r.WithContext(ctx))
	})
}
func (s Service) auth(action string, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant := r.PathValue("tenant")
		if !financial.ValidID(tenant) {
			fail(w, r, 404, "not_found")
			return
		}
		var p identity.Principal
		if key, ok := apiKey(r); ok {
			if p, ok = s.keyHolder(w, r, key, tenant); !ok {
				return
			}
		} else if pass, ok := appToken(r); ok {
			var e error
			if p, e = s.apps().Principal(r.Context(), pass, tenant); e != nil {
				s.identityErr(w, r, e)
				return
			}
		} else {
			login, token, ok := s.credentials(w, r)
			if !ok {
				return
			}
			var e error
			if p, e = login.Verify(r.Context(), token, tenant); e != nil {
				s.identityErr(w, r, e)
				return
			}
		}
		if p.TenantID != tenant || !p.Allows(action) {
			fail(w, r, 403, "forbidden")
			return
		}
		if !s.allowed(w, r, tenant+":"+store.Actor(p)) {
			return
		}
		done, ok := s.turns.take(r.Context(), tenant)
		if !ok {
			w.Header().Set("Retry-After", "1")
			fail(w, r, 503, "shop_busy")
			return
		}
		defer done()
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// bearer returns the request's access token, or answers 401.
func bearer(w http.ResponseWriter, r *http.Request) (string, bool) {
	header := r.Header.Values("Authorization")
	if len(header) == 1 {
		token, ok := strings.CutPrefix(header[0], "Bearer ")
		if ok && token != "" && !strings.ContainsAny(token, " \t\r\n") {
			return token, true
		}
	}
	fail(w, r, 401, "unauthenticated")
	return "", false
}
func (s Service) identityErr(w http.ResponseWriter, r *http.Request, e error) {
	if errors.Is(e, identity.ErrUnavailable) {
		s.logFailure(r, "identity_unavailable", e)
		fail(w, r, 503, "identity_unavailable")
		return
	}
	fail(w, r, 401, "unauthenticated")
}

// perMinute is how often one person may ask. Opening a page takes up to ten requests, and a download of
// a long list up to a hundred.
const perMinute = 300

// allowed applies the rate limit, answering the request itself when it is exceeded or unavailable.
func (s Service) allowed(w http.ResponseWriter, r *http.Request, key string) bool {
	ok, e := s.Limit.Allow(r.Context(), key, perMinute)
	if e != nil {
		s.logFailure(r, "rate_limit_unavailable", e)
		fail(w, r, 503, "rate_limit_unavailable")
		return false
	}
	if !ok {
		s.Metrics.Rejected.Add(1)
		w.Header().Set("Retry-After", "60")
		fail(w, r, 429, "rate_limited")
	}
	return ok
}

// myMerchants tells a signed-in person which merchants they can open. An empty list is a normal answer.
func (s Service) myMerchants(w http.ResponseWriter, r *http.Request) {
	login, token, ok := s.credentials(w, r)
	if !ok {
		return
	}
	p, out, e := login.Merchants(r.Context(), token)
	if e != nil {
		s.identityErr(w, r, e)
		return
	}
	if s.allowed(w, r, "me:"+store.Actor(p)) {
		write(w, 200, map[string]any{"items": out})
	}
}
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	mt, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || mt != "application/json" {
		fail(w, r, 415, "json_required")
		return false
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e = d.Decode(v); e != nil {
		var max *http.MaxBytesError
		if errors.As(e, &max) {
			fail(w, r, 413, "body_too_large")
		} else {
			fail(w, r, 400, "invalid_json")
		}
		return false
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		fail(w, r, 400, "invalid_json")
		return false
	}
	return true
}

// logFailure records the route pattern (never the concrete URL) and a redacted cause.
func (s Service) logFailure(r *http.Request, code string, e error) {
	id, _ := r.Context().Value(ridKey{}).(string)
	s.Log.Error("request failed", "request_id", id, "route", r.Pattern, "code", code, "reason", telemetry.Describe(e))
}
func (s Service) respondErr(w http.ResponseWriter, r *http.Request, e error) {
	var lent store.MandateError
	switch {
	case errors.As(e, &lent):
		fail(w, r, 409, "mandate_"+lent.Why)
	case errors.Is(e, store.ErrMandateMissing):
		fail(w, r, 404, "mandate_not_found")
	case errors.Is(e, store.ErrMandateMember):
		fail(w, r, 404, "member_not_found")
	case errors.Is(e, store.ErrMandateNeedMore):
		fail(w, r, 409, "mandate_more_approvers")
	case errors.Is(e, store.ErrNotFound):
		fail(w, r, 404, "not_found")
	case errors.Is(e, store.ErrPersonMissing):
		fail(w, r, 404, "person_not_found")
	case errors.Is(e, identity.ErrUnauthenticated):
		fail(w, r, 401, "unauthenticated")
	case errors.Is(e, store.ErrUsedOutside):
		fail(w, r, 409, "account_used_elsewhere")
	case errors.Is(e, store.ErrAccountMissing):
		fail(w, r, 404, "account_not_found")
	case errors.Is(e, store.ErrCurrency):
		fail(w, r, 422, "currency_not_approved")
	case errors.Is(e, store.ErrDoNotMix):
		fail(w, r, 409, "accounts_do_not_mix")
	case errors.Is(e, store.ErrAccountFrozen):
		fail(w, r, 409, "account_frozen")
	case errors.Is(e, store.ErrAccountClosed):
		fail(w, r, 409, "account_not_open")
	case errors.Is(e, store.ErrAccountState):
		fail(w, r, 409, "wrong_account_state")
	case errors.Is(e, store.ErrAccountNotEmpty):
		fail(w, r, 409, "account_not_empty")
	case errors.Is(e, store.ErrCreditTwice):
		fail(w, r, 409, "credit_already_counted")
	case errors.Is(e, store.ErrConflict):
		fail(w, r, 409, "conflict")
	case errors.Is(e, store.ErrTooFewApprovers):
		fail(w, r, 409, "too_few_approvers")
	case errors.Is(e, store.ErrExpired):
		fail(w, r, 409, "request_expired")
	case errors.Is(e, store.ErrExpiry):
		fail(w, r, 422, "invalid_expires_at")
	case errors.Is(e, store.ErrPaymentNotFound):
		fail(w, r, 404, "payment_not_found")
	case errors.Is(e, store.ErrPaymentNotRefundable):
		fail(w, r, 409, "payment_not_refundable")
	case errors.Is(e, store.ErrRefundExceedsPayment):
		fail(w, r, 409, "refund_exceeds_payment")
	case errors.Is(e, store.ErrNotEnoughFunds):
		fail(w, r, 409, "not_enough_available")
	case errors.Is(e, store.ErrStoppedByRisk):
		fail(w, r, 409, "stopped_by_risk_check")
	case errors.Is(e, store.ErrBankAccountNew):
		fail(w, r, 409, "bank_account_too_new")
	case errors.Is(e, store.ErrOverPaymentLimit):
		fail(w, r, 409, "over_payment_limit")
	case errors.Is(e, store.ErrOverDailyLimit):
		fail(w, r, 409, "over_daily_limit")
	case errors.Is(e, store.ErrOverMonthlyLimit):
		fail(w, r, 409, "over_monthly_limit")
	case errors.Is(e, store.ErrRecipientNotFound):
		fail(w, r, 404, "recipient_not_found")
	case errors.Is(e, store.ErrRecipientDisabled):
		fail(w, r, 409, "recipient_disabled")
	case errors.Is(e, store.ErrForbidden):
		fail(w, r, 403, "forbidden")
	case errors.Is(e, store.ErrInvalid):
		fail(w, r, 422, "invalid_request")
	case errors.Is(e, store.ErrDeliveryOpen):
		fail(w, r, 409, "delivery_in_progress")
	case errors.Is(e, store.ErrTooManyEvents):
		fail(w, r, 422, "too_many_events")
	case errors.Is(e, store.ErrEndpointOff):
		fail(w, r, 409, "endpoint_disabled")
	case errors.Is(e, store.ErrTooManyEndpoints):
		fail(w, r, 409, "too_many_endpoints")
	case errors.Is(e, webhook.ErrURL):
		fail(w, r, 422, "webhook_url_not_allowed")
	case errors.Is(e, store.ErrTooManyKeys):
		fail(w, r, 409, "too_many_keys")
	case store.IsPending(e):
		fail(w, r, 409, "payment_pending")
	case errors.Is(e, store.ErrNoProvider):
		w.Header().Set("Retry-After", "60")
		fail(w, r, 503, "provider_unavailable")
	case errors.Is(e, store.ErrAlreadyPaid):
		fail(w, r, 409, "already_paid")
	case errors.Is(e, store.ErrClosed):
		fail(w, r, 410, "checkout_closed")
	case errors.Is(e, store.ErrBlocked):
		fail(w, r, 423, "temporarily_blocked")
	case errors.Is(e, store.ErrEmailRequired):
		fail(w, r, 422, "email_required")
	case errors.Is(e, store.ErrMethod):
		fail(w, r, 422, "method_not_offered")
	case errors.Is(e, store.ErrWrongStep):
		fail(w, r, 409, "wrong_step")
	default:
		s.logFailure(r, "internal_error", e)
		fail(w, r, 500, "internal_error")
	}
}
func pathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !financial.ValidID(id) {
		fail(w, r, 404, "not_found")
		return "", false
	}
	return id, true
}
func (s Service) create(w http.ResponseWriter, r *http.Request) {
	k := r.Header.Values("Idempotency-Key")
	if len(k) != 1 || !financial.ValidKey(k[0]) {
		fail(w, r, 400, "invalid_idempotency_key")
		return
	}
	var in financial.CreateIntent
	if !decode(w, r, &in) {
		return
	}
	if in.MandateID == "" && !principal(r).Allows("create") {
		fail(w, r, 403, "forbidden")
		return
	}
	if in.Validate() != nil {
		fail(w, r, 422, "invalid_intent")
		return
	}
	// A shop's server may ask for refunds, which a person still approves, but never for transfers here: payouts to a recipient go through createPayout.
	if p := principal(r); p.Role == identity.KeyRole {
		if in.Kind == "transfer" || (in.Kind == "payment" && !keysApp(p, &in.ApplicationID)) {
			fail(w, r, 403, "forbidden")
			return
		}
	} else if in.Kind != "payment" && !verified(w, r) {
		return
	}
	out, replay, e := s.Finance.Create(r.Context(), principal(r), in, k[0])
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
		write(w, 200, out)
		return
	}
	write(w, 201, out)
}
func (s Service) get(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.Get(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, out)
}
func (s Service) truth(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.Get(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"intent_id": out.ID, "state": out.State, "processing_mode": "sandbox", "authoritative_for_live_money": false, "source": "CUFS sandbox state", "financial_finality": false})
}

// reason reads why somebody decides, and checks that they did a second step.
func (s Service) reason(w http.ResponseWriter, r *http.Request) (string, bool) {
	reason, ok := s.reasonOnly(w, r)
	return reason, ok && verified(w, r)
}

// reasonOnly leaves the second step to the caller.
func (s Service) reasonOnly(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		Reason string `json:"reason"`
	}
	if !decode(w, r, &body) {
		return "", false
	}
	return goodReason(w, r, body.Reason)
}
func goodReason(w http.ResponseWriter, r *http.Request, reason string) (string, bool) {
	reason = strings.TrimSpace(reason)
	if len(reason) < 1 || len(reason) > 500 {
		fail(w, r, 422, "invalid_reason")
		return "", false
	}
	return reason, true
}
func (s Service) decide(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var in struct {
			Reason    string `json:"reason"`
			MandateID string `json:"mandate_id"`
		}
		if !decode(w, r, &in) {
			return
		}
		if in.MandateID == "" && !principal(r).Allows("approve") {
			fail(w, r, 403, "forbidden")
			return
		}
		if in.MandateID != "" && !financial.ValidID(in.MandateID) {
			fail(w, r, 404, "mandate_not_found")
			return
		}
		reason, ok := goodReason(w, r, in.Reason)
		if !ok || !verified(w, r) {
			return
		}
		out, e := s.Finance.DecideWith(r.Context(), principal(r), id, decision, reason, in.MandateID)
		if e != nil {
			s.respondErr(w, r, e)
			return
		}
		write(w, 200, out)
	}
}
func (s Service) confirm(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.ConfirmSandbox(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, out)
}
func (s Service) balance(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.Balance(r.Context(), principal(r))
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, out)
}
func (s Service) pricing(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.Pricing(r.Context(), principal(r))
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, out)
}
func (s Service) registryCreate(k string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Value string `json:"value"`
		}
		if !decode(w, r, &body) {
			return
		}
		body.Value = strings.TrimSpace(body.Value)
		// Only fictional non-PII references and names. Never submit card/account/identity data.
		if len(body.Value) < 1 || len(body.Value) > 100 {
			fail(w, r, 422, "invalid_value")
			return
		}
		out, e := s.Finance.RegistryCreate(r.Context(), principal(r), k, body.Value)
		if e != nil {
			s.respondErr(w, r, e)
			return
		}
		write(w, 201, out)
	}
}
