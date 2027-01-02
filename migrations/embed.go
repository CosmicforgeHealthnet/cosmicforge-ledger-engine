package migrations

import "embed"

//go:embed *.sql
var Files embed.FS

// Ordered lists every migration; a file's version is its position, starting at 1.
// Append only: applied files are checksummed and must never change.
var Ordered = []string{"001_foundation.sql", "002_integrity.sql", "003_linked_refunds.sql", "004_my_merchants.sql", "005_accounts.sql", "006_notifications.sql", "007_sign_up.sql", "008_second_step.sql", "009_team.sql", "010_payment_details.sql", "011_my_sessions.sql", "012_owner_approves.sql", "013_fees.sql", "014_bank_accounts.sql", "015_settlements.sql", "016_disputes.sql", "017_api_keys.sql", "018_checkout_sessions.sql", "019_webhooks.sql", "020_delivery_logs.sql", "021_sandbox_runs.sql", "022_recipients.sql", "023_payouts.sql", "024_saved_cards.sql", "025_refund_webhooks.sql", "026_checkout_metadata.sql", "027_executions.sql", "028_ledger.sql", "029_plans.sql", "030_limits.sql", "031_risk.sql", "032_settlement_execution.sql", "033_bank_statements.sql", "034_backups_alerts.sql", "035_payout_batches.sql", "036_request_closings.sql", "037_approval_rules.sql", "038_financial_accounts.sql", "039_shared_identity.sql", "040_staff.sql", "041_providers.sql", "042_provider_messages.sql", "043_privacy.sql", "044_own_data.sql", "045_main_keys.sql", "046_mandates.sql", "047_fraud_signals.sql", "048_event_order.sql", "049_payment_truth.sql", "050_recipient_person.sql"}

// Required is the oldest schema version this build can run against.
func Required() int { return len(Ordered) }

// Compatible accepts schemas newer than this build. Releases migrate before replacing
// tasks, so the previous image must keep starting for restarts and rollback to work.
// This relies on every migration being backward compatible (expand/contract).
func Compatible(applied int) bool { return applied >= Required() }
