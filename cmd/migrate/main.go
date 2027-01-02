package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/cosmicforge-fintech/cufs/internal/config"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/cosmicforge-fintech/cufs/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"log/slog"
	"os"
	"time"
)

func main() {
	if e := run(); e != nil {
		slog.Error("migration failed", "reason", e.Error())
		os.Exit(1)
	}
	slog.Info("migrations complete")
}
func run() error {
	c, e := config.LoadRuntime("migrate")
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, e := store.Connect(ctx, c)
	if e != nil {
		return e
	}
	defer pool.Close()
	lock, e := pool.Acquire(ctx)
	if e != nil {
		return errors.New("migration lock connection unavailable")
	}
	defer lock.Release()
	var ok bool
	if e = lock.QueryRow(ctx, "select pg_try_advisory_lock(642261401)").Scan(&ok); e != nil || !ok {
		return errors.New("another migration is running")
	}
	defer lock.Exec(context.Background(), "select pg_advisory_unlock(642261401)")
	_, e = lock.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS cufs; REVOKE ALL ON SCHEMA cufs FROM PUBLIC;
 CREATE TABLE IF NOT EXISTS cufs.schema_migrations(version integer PRIMARY KEY,checksum text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now());
 CREATE TABLE IF NOT EXISTS cufs.database_environment(singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),environment text NOT NULL CHECK(environment IN ('local','staging','production')))`)
	if e != nil {
		return errors.New("migration metadata unavailable")
	}
	if _, e = lock.Exec(ctx, "insert into cufs.database_environment(singleton,environment) values(true,$1) on conflict do nothing", c.Environment); e != nil {
		return errors.New("environment marker failed")
	}
	var target string
	if e = lock.QueryRow(ctx, "select environment from cufs.database_environment where singleton=true").Scan(&target); e != nil || target != c.Environment {
		return errors.New("database deployment environment mismatch")
	}
	for i, name := range migrations.Ordered {
		version := i + 1
		b, e := migrations.Files.ReadFile(name)
		if e != nil {
			return e
		}
		v := sha256.Sum256(b)
		checksum := hex.EncodeToString(v[:])
		tx, e := lock.Begin(ctx)
		if e != nil {
			return errors.New("begin migration failed")
		}
		var old string
		e = tx.QueryRow(ctx, "select checksum from cufs.schema_migrations where version=$1", version).Scan(&old)
		if e == nil {
			_ = tx.Rollback(ctx)
			if old != checksum {
				return fmt.Errorf("migration %d checksum mismatch", version)
			}
			continue
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			_ = tx.Rollback(ctx)
			return errors.New("migration lookup failed")
		}
		if _, e = tx.Exec(ctx, string(b)); e == nil {
			_, e = tx.Exec(ctx, "insert into cufs.schema_migrations(version,checksum) values($1,$2)", version, checksum)
		}
		if e != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migration %d SQL failed (%s); inspect database administrator logs", version, telemetry.Describe(e))
		}
		if e = tx.Commit(ctx); e != nil {
			return fmt.Errorf("migration %d commit failed", version)
		}
	}
	m, e := rivermigrate.New(riverpgxv5.New(pool), nil)
	if e != nil {
		return errors.New("River migrator initialization failed")
	}
	if _, e = m.Migrate(ctx, rivermigrate.DirectionUp, nil); e != nil {
		return fmt.Errorf("River migration failed (%s)", telemetry.Describe(e))
	}
	// Role creation/bootstrap is infrastructure-owned. No runtime role can grant itself access.
	_, e = lock.Exec(ctx, `GRANT USAGE ON SCHEMA cufs TO cufs_api,cufs_worker;
 GRANT SELECT ON cufs.schema_migrations,cufs.database_environment TO cufs_api,cufs_worker;
 GRANT EXECUTE ON FUNCTION cufs.membership_role(text,text,uuid),cufs.merchants_of(text,text),cufs.account_password(text),cufs.sign_in_failed(text),
 cufs.open_session(uuid,text,text,text,text),cufs.session_account(text),cufs.close_session(text),cufs.password_code_email(text),cufs.set_password(text,text),
 cufs.session_peek(text),cufs.request_password(text),cufs.my_notifications(uuid,integer,integer),cufs.my_unread(uuid),cufs.mark_read(uuid,uuid,boolean),
 cufs.my_settings(uuid),cufs.set_setting(uuid,text,boolean),
 cufs.sign_up(text,text,text),cufs.open_sign_up(text),cufs.confirm_sign_up(text),
 cufs.begin_sign_in(text,uuid,text,text),cufs.begin_confirm(text,text),cufs.try_challenge(text),cufs.finish_challenge(text,bigint,text,text,text,text,boolean),
 cufs.fail_challenge(text,text),cufs.challenge_again(text),cufs.session_fresh(text),cufs.second_step_state(uuid),cufs.start_authenticator(text,bytea),
 cufs.pending_authenticator(text),cufs.confirm_authenticator(text,uuid,bigint,text[]),cufs.remove_authenticator(text),cufs.new_backup_codes(text,text[]),
 cufs.team_members(text,uuid),cufs.team_invitations(text,uuid),cufs.invite_member(text,uuid,text,text),cufs.cancel_invitation(text,uuid,uuid),
 cufs.change_member(text,uuid,uuid,text),cufs.open_invitation(text),cufs.accept_invitation(text,text),
 cufs.name_session(text,text),cufs.my_sessions(text),cufs.close_other_sessions(text),cufs.api_key_principal(text,uuid),
 cufs.add_checkout_link(text,uuid,uuid),cufs.checkout_link(text),cufs.close_period(date,text) TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.notify_event(uuid,uuid),cufs.account_notice(uuid),cufs.email_password_code(uuid,text),cufs.notify_account(uuid),
 cufs.notification_mail(uuid),cufs.finish_mail(uuid,boolean),cufs.clean_up(),
 cufs.sign_up_notice(uuid),cufs.email_sign_up_code(uuid,text),cufs.challenge_mail(uuid),
 cufs.invitation_notice(uuid),cufs.email_invitation_code(uuid,text),cufs.notify_team(uuid),cufs.notify_bank(uuid,uuid),cufs.notify_settlement(uuid,uuid),cufs.notify_dispute(uuid,uuid),
 cufs.receipt_mail(uuid,uuid),cufs.finish_receipt(uuid,uuid,boolean),
 cufs.queue_webhooks(uuid,uuid),cufs.webhook_to_send(uuid,uuid),cufs.webhook_attempted(uuid,uuid,integer,text,integer,text,timestamptz),
 cufs.begin_execution(uuid,uuid,interval),cufs.delay_execution(uuid,uuid,interval),cufs.finish_execution(uuid,uuid,text,text,text,text),cufs.stalled_executions(interval,integer),
 cufs.advance_plan(uuid,uuid),cufs.begin_undo(uuid,uuid,integer,interval),cufs.delay_undo(uuid,uuid,integer,interval),cufs.finish_undo(uuid,uuid,integer,text,text,text,text),
 cufs.stalled_plans(interval,integer),cufs.notify_plan(uuid,uuid),cufs.recheck_execution(uuid,uuid),cufs.check_risk(uuid,uuid),
 cufs.begin_settlement(uuid,uuid,interval),cufs.delay_settlement(uuid,uuid,interval),cufs.finish_settlement(uuid,uuid,text,text,text,text),cufs.stalled_settlements(interval,integer),
 cufs.due_alerts(integer,interval,interval),cufs.alerts_told(),
 cufs.batch_to_send(uuid,uuid),cufs.finish_batch(uuid,uuid),cufs.notify_batch(uuid,uuid),cufs.expire_requests(integer),cufs.apply_app_event(uuid,uuid) TO cufs_worker;
 GRANT SELECT,INSERT ON cufs.intents,cufs.idempotency,cufs.approvals,cufs.ledger_accounts,cufs.journal,cufs.audit_events,cufs.outbox,cufs.applications,cufs.customers TO cufs_api;
 GRANT UPDATE(state,updated_at,fee_minor,tariff,channel) ON cufs.intents TO cufs_api;
 GRANT SELECT ON cufs.tariffs,cufs.executions TO cufs_api;
 GRANT SELECT,INSERT ON cufs.bank_accounts,cufs.bank_requests TO cufs_api;
 GRANT UPDATE(state,is_default) ON cufs.bank_accounts TO cufs_api;
 GRANT UPDATE(state,checker,by_owner,reason,decided_at) ON cufs.bank_requests TO cufs_api;
 GRANT SELECT,INSERT ON cufs.settlements,cufs.settlement_payments TO cufs_api;
 GRANT UPDATE(state,matched_by,matched_at) ON cufs.settlements TO cufs_api;
 GRANT SELECT,INSERT ON cufs.disputes,cufs.dispute_files TO cufs_api;
 GRANT UPDATE(state,statement,submitted_by,submitted_at,accepted_by,closed_at) ON cufs.disputes TO cufs_api;
 GRANT UPDATE(name,type,content,uploaded_by,uploaded_at) ON cufs.dispute_files TO cufs_api;
 GRANT SELECT,INSERT ON cufs.api_keys TO cufs_api;
 GRANT UPDATE(revoked_by,revoked_at) ON cufs.api_keys TO cufs_api;
 GRANT SELECT,INSERT ON cufs.checkout_sessions TO cufs_api;
 GRANT UPDATE(customer_email,state,expires_at,updated_at,method,card_brand,card_last4,failures,blocked_until,transfer_bank,transfer_account,
  received_minor,returned_minor,paid_at,closed_at,receipt_state) ON cufs.checkout_sessions TO cufs_api;
 GRANT SELECT,INSERT ON cufs.webhook_endpoints,cufs.webhook_deliveries TO cufs_api;
 GRANT UPDATE(url,description,events,enabled,secret_nonce,previous_nonce,previous_until,updated_at,key_id,sealed_secret,sealed_previous) ON cufs.webhook_endpoints TO cufs_api;
 GRANT SELECT ON cufs.webhook_attempts TO cufs_api;
 GRANT SELECT,INSERT ON cufs.sandbox_runs TO cufs_api;
 GRANT SELECT,INSERT ON cufs.recipients TO cufs_api;
 GRANT UPDATE(state,disabled_by,disabled_at,subject_ref) ON cufs.recipients TO cufs_api;
 GRANT SELECT,INSERT ON cufs.saved_cards TO cufs_api;
 GRANT UPDATE(state,removed_by,removed_at) ON cufs.saved_cards TO cufs_api;
 GRANT UPDATE(save_requested,card_exp_month,card_exp_year,saved_card_id) ON cufs.checkout_sessions TO cufs_api;
 GRANT SELECT,INSERT ON cufs.ledger_requests,cufs.postings,cufs.posting_lines TO cufs_api;
 GRANT UPDATE(state,checker,by_owner,decision_reason,decided_at) ON cufs.ledger_requests TO cufs_api;
 GRANT SELECT ON cufs.limit_maximums,cufs.risk_rules,cufs.risk_checks TO cufs_api;
 GRANT SELECT,INSERT ON cufs.limit_requests TO cufs_api;
 GRANT UPDATE(state,checker,by_owner,decision_reason,decided_at) ON cufs.limit_requests TO cufs_api;
 GRANT SELECT,INSERT ON cufs.plans,cufs.plan_steps TO cufs_api;
 GRANT UPDATE(state,updated_at,checker,by_owner,decision_reason,decided_at) ON cufs.plans TO cufs_api;
 GRANT UPDATE(state,posting_id,intent_id) ON cufs.plan_steps TO cufs_api;
 GRANT SELECT,INSERT ON cufs.payout_batches,cufs.payout_batch_items TO cufs_api;
 GRANT UPDATE(state,updated_at,checker,by_owner,decision_reason,decided_at) ON cufs.payout_batches TO cufs_api;
 GRANT UPDATE(intent_id) ON cufs.payout_batch_items TO cufs_api;
 GRANT SELECT,INSERT ON cufs.approval_rules,cufs.approval_votes TO cufs_api;
 GRANT UPDATE(state,checker,by_owner,decision_reason,decided_at) ON cufs.approval_rules TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.possible_approvers(uuid),cufs.approvers_for(uuid,text,uuid),cufs.votes_for(uuid,cufs.approval_subject,text),cufs.approvals_of(uuid,text,uuid) TO cufs_api;
 GRANT SELECT,INSERT ON cufs.mandates TO cufs_api;
 GRANT UPDATE(revoked_at,revoked_by,revoke_reason) ON cufs.mandates TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.mandate_used(uuid,uuid,uuid),cufs.mandate_stops(uuid,uuid,text,text,text,bigint,uuid,uuid),cufs.member_email(text) TO cufs_api;
 GRANT SELECT,INSERT ON cufs.financial_accounts,cufs.account_changes,cufs.account_moves TO cufs_api;
 GRANT UPDATE(state,updated_at) ON cufs.financial_accounts TO cufs_api;
 GRANT UPDATE(state,checker,by_owner,decision_reason,decided_at) ON cufs.account_changes,cufs.account_moves TO cufs_api;
 GRANT SELECT ON cufs.currencies,cufs.account_positions TO cufs_api;
 GRANT SELECT ON cufs.request_closings TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.cancel_batch(uuid,uuid,text,text),cufs.close_request(uuid,uuid,text,text,uuid) TO cufs_api;
 GRANT SELECT,INSERT ON cufs.bank_statements,cufs.bank_lines,cufs.bank_matches TO cufs_api;
 GRANT SELECT ON cufs.clearing_entries,cufs.settled_payments,cufs.ledger_lines,cufs.ledger_periods,cufs.ledger_period_balances TO cufs_api;
 GRANT SELECT ON cufs.app_event_types,cufs.app_events,cufs.app_outcomes TO cufs_api;
 GRANT INSERT ON cufs.app_events TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.app_pass(text,text,text,text[]),cufs.app_principal(text,uuid),cufs.app_event_key(uuid),cufs.revoke_app_pass(text,text,text),
 cufs.sign_in_app(text,text,text),cufs.allow_app(text,text,text,text,text,text[],text),cufs.exchange_app_code(text,text,text,text,text,text,text),
 cufs.pass_holder(text),cufs.my_apps(text),cufs.disconnect_app(text,text),cufs.app_person(uuid,uuid,text),cufs.put_app_person(uuid,text,text[]) TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.staff_me(text),cufs.staff_cases(text),cufs.staff_case(text,uuid,uuid),cufs.staff_case_history(text,uuid,uuid),cufs.staff_case_act(text,uuid,uuid,text,text),
 cufs.staff_list(text),cufs.staff_put(text,text,text,text,text),cufs.staff_stop(text,uuid,text),cufs.staff_lend(text,uuid,text,integer,text),cufs.staff_lend_end(text,uuid),
 cufs.staff_lend_review(text,uuid,text),cufs.staff_lends(text),cufs.staff_log(text,uuid,uuid,uuid,timestamptz,timestamptz,integer,integer) TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.take_provider(uuid,text,text,text,bigint,uuid,text,text[],boolean,text,jsonb),cufs.note_answer(uuid,text,text,boolean,boolean,text,text,text,text) TO cufs_api,cufs_worker;
 GRANT EXECUTE ON FUNCTION cufs.provider_of(uuid,text,text,text,bigint,uuid,text) TO cufs_worker;
 GRANT EXECUTE ON FUNCTION cufs.usable_providers(text,text,bigint,text[],text),cufs.note_health(text,text,boolean,boolean),cufs.resume_charge(uuid,uuid),cufs.abandon_charge(uuid,uuid),
 cufs.payment_pending(uuid,uuid),cufs.due_charges(integer),cufs.staff_providers(text) TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.receive_message(text,text,text,text,text,bigint,text,timestamptz,timestamptz,text),cufs.end_message(uuid,text,uuid),cufs.due_credits(integer),
 cufs.credit_target(text,text),cufs.book_credit(uuid,uuid,uuid,bigint,text),cufs.staff_messages(text,text) TO cufs_api;
 GRANT SELECT ON cufs.consent_purposes,cufs.consents,cufs.privacy_requests TO cufs_api;
 GRANT INSERT ON cufs.consents,cufs.privacy_requests TO cufs_api;
 GRANT UPDATE(withdrawn_at,withdrawn_by) ON cufs.consents TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.erase_customer(uuid,uuid,text,text),cufs.erase_checkout(uuid,uuid,text,text),cufs.correct_customer(uuid,uuid,text,text,text,text),
 cufs.staff_holds(text,boolean),cufs.staff_hold(text,uuid,uuid,uuid,text),cufs.staff_hold_end(text,uuid,text) TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.my_data(text),cufs.request_email_change(text,text),cufs.confirm_email_change(text,text),cufs.close_account(text,text),
 cufs.staff_proofs(text,uuid,text),cufs.staff_proof_add(text,uuid,text,uuid,text,text,text,text,date,date),cufs.staff_proof_act(text,uuid,text,text),cufs.shop_proofs(uuid) TO cufs_api;
 GRANT SELECT ON cufs.signal_kinds TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.report_signal(uuid,uuid,uuid,text,text,text,timestamptz,text,text,text),cufs.withdraw_signal(uuid,uuid,text,text,text),
 cufs.app_signals(uuid,uuid,uuid,integer,integer),cufs.staff_signals(text,text,uuid,integer,integer),cufs.staff_signal_act(text,uuid,text,text),cufs.staff_case_basis(text,uuid,uuid) TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.provider_evidence(uuid,uuid) TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.replay_webhooks(uuid,uuid,timestamptz,timestamptz,uuid),cufs.staff_record_events(text,uuid,uuid),cufs.staff_replay(text,uuid,uuid,text),cufs.staff_retry_message(text,uuid,text) TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.forget_old(integer),cufs.account_mail(uuid),cufs.email_change_code(uuid,text) TO cufs_worker;
 GRANT EXECUTE ON FUNCTION cufs.handle_message(uuid) TO cufs_worker;
 GRANT EXECUTE ON FUNCTION cufs.main_key_used(text,text[]) TO cufs_api,cufs_worker;
 GRANT EXECUTE ON FUNCTION cufs.key_of(text),cufs.mark_authenticator(text,text),cufs.mark_backup_codes(text,text),cufs.old_backup_codes(uuid,text) TO cufs_api;
 GRANT EXECUTE ON FUNCTION cufs.authenticators_to_move(text,uuid,integer),cufs.authenticator_moved(uuid,bytea,bytea,text),cufs.endpoints_to_move(text),
 cufs.endpoint_moved(uuid,uuid,text,text,bytea,bytea,text),cufs.webhook_keys(uuid,uuid),cufs.backup_codes_to_tell(text,integer) TO cufs_worker;
 GRANT SELECT ON cufs.outbox TO cufs_worker;
 GRANT INSERT,SELECT ON cufs.event_receipts TO cufs_worker;
 GRANT USAGE ON SCHEMA public TO cufs_api,cufs_worker;
 GRANT SELECT,INSERT,UPDATE ON ALL TABLES IN SCHEMA public TO cufs_api;
 GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA public TO cufs_worker;
 GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA public TO cufs_api,cufs_worker;
 REVOKE CREATE ON SCHEMA public FROM PUBLIC,cufs_api,cufs_worker;`)
	if e != nil {
		return fmt.Errorf("database role grants failed (%s)", telemetry.Describe(e))
	}
	// API has no permission to use local credential lookups outside local deployments.
	if c.Environment == "local" {
		_, e = lock.Exec(ctx, "GRANT EXECUTE ON FUNCTION cufs.authenticate_local(text,uuid),cufs.local_merchant(text) TO cufs_api")
	} else {
		_, e = lock.Exec(ctx, "REVOKE EXECUTE ON FUNCTION cufs.authenticate_local(text,uuid),cufs.local_merchant(text) FROM cufs_api")
	}
	if e != nil {
		return errors.New("local auth grant failed")
	}
	return nil
}
