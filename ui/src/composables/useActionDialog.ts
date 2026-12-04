import { isCancel } from 'axios';
import { computed, onScopeDispose, ref, watch } from 'vue';

import { type ActionTarget, callAction } from '@/api/client/action';
import {
	type ApiError,
	apiErrorMessage,
	getApiError,
	isUnauthorized,
} from '@/api/client/apiError';
import type {
	WebitelDcctlV1Operation as Operation,
	WebitelDcctlV1StateRecord as StateRecord,
} from '@/api/gen/_models';
import { getOperationService } from '@/api/gen/operation-service/operation-service';
import { useStatusStore } from '@/stores/status';
import { isAlwaysTyped } from '@/utils/actionAvailability';
import {
	blockingChecks,
	buildConfirmation,
	type ConfirmationField,
	type ConfirmationNeed,
	needSignature,
	type Preview,
	previewOfOperation,
	previewOfPreflight,
	RECORD_FIELDS,
	requiredConfirmations,
} from '@/utils/actionPreview';
import { resourceId } from '@/utils/datacenterSummary';
import { isOlderOperation } from '@/utils/operationView';

/**
 * `choosing`: `resolve` waits for a winner, `chooseRecord` for a payload. `checking`: the dry run runs.
 * `ready`: the dry run answered (see `outcome`). `submitting`: the real call runs.
 * `done`: the operation exists (`result`).
 */
export type DialogPhase =
	| 'choosing'
	| 'checking'
	| 'ready'
	| 'submitting'
	| 'done';

/**
 * What the dry run said. `ok`: the action can run. `confirm`: it can run once
 * the confirmations are given. `blocked`: a check rejects it. `refused`: any
 * other refusal (a busy lock, a running operation, 503).
 */
export type DryRunOutcome = 'ok' | 'confirm' | 'blocked' | 'refused';

export interface Refusal {
	error: unknown;
	/** The API error body, `null` when the request failed without one (network). */
	api: ApiError | null;
	/** A read that failed while the dialog looked for the current operation; secondary to `error`. */
	readError?: string;
}

const newRequestId = () => crypto.randomUUID();

/**
 * The real call was refused for the unread copies by the check under the lock:
 * its preflight holds that check alone, without the plan. Replacing the preview
 * with it would drop the plan and the other confirmations.
 */
const isNarrowCopiesRefusal = (error: unknown): boolean => {
	const api = getApiError(error);
	return (
		api?.id === 'dcctl.confirmation.required' &&
		!!api.preflight &&
		!api.preflight.steps?.length &&
		(api.preflight.checks ?? []).some(
			(check) =>
				check.result === 'FAIL' &&
				check.confirmation === 'unread_operation_copies',
		)
	);
};

/**
 * The flow of the action dialog: a dry run first, then, once the operator has
 * given the confirmations and typed the name, the real call. `targetName` is the
 * name to type for `resume`: the datacenter the operation targets.
 */
export const useActionDialog = (
	base: ActionTarget,
	targetName?: string,
	/**
	 * `chooseRecord` and `reseed`: the record confirmation as the status shows
	 * it now, for the chosen payload; `null` when there is none (the payload
	 * is gone, there is nothing to copy).
	 */
	recordNeed: (
		chosen: StateRecord | undefined,
	) => ConfirmationNeed | null = () => null,
	/**
	 * `resume` and `abandon`: the operation the page shows now. The dialog sends
	 * the etag of the one the operator saw, and starts over when this changes.
	 */
	watched?: () => Operation | undefined,
) => {
	const statusStore = useStatusStore();
	const isRecordKind = base.kind === 'chooseRecord' || base.kind === 'reseed';
	const phase = ref<DialogPhase>(
		base.kind === 'resolve' || base.kind === 'chooseRecord'
			? 'choosing'
			: 'checking',
	);
	const preview = ref<Preview | null>(null);
	const outcome = ref<DryRunOutcome | null>(null);
	const refusal = ref<Refusal | null>(null);
	const accepted = ref<ConfirmationField[]>([]);
	const typed = ref('');
	const winner = ref('');
	const chosen = ref<StateRecord>();
	/** The real call found more to confirm than the dry run showed. */
	const factsChanged = ref(false);
	const result = ref<Operation | null>(null);
	const isOperationKind = base.kind === 'resume' || base.kind === 'abandon';
	/** The operation the operator is looking at: its etag goes to the dry run and to the real call. */
	const shown = ref<Operation | undefined>(watched?.());
	/** The operation changed while the dialog was open. */
	const operationChanged = ref(false);
	/** The operation came without its etag: the server would refuse every call. */
	const missingEtag = computed(
		() => isOperationKind && !!shown.value && !shown.value.etag,
	);
	/** The operation is no longer interrupted: nothing is left to resume or abandon. */
	const operationFinal = computed(
		() =>
			isOperationKind &&
			!!shown.value?.state &&
			shown.value.state !== 'INTERRUPTED',
	);

	// Generated once per dialog; a new one only when the body changes (`resolve`: another winner).
	let requestId = newRequestId();
	let sequence = 0;
	let controller: AbortController | undefined;

	const target = (): ActionTarget => {
		if (base.kind === 'resolve') return { ...base, winner: winner.value };
		if (base.kind === 'chooseRecord') return { ...base, record: chosen.value };
		if (isOperationKind) return { ...base, etag: shown.value?.etag };
		return base;
	};

	/** The record confirmation of the status now; what the operator accepts. */
	const liveRecordNeed = computed(() =>
		isRecordKind ? recordNeed(chosen.value) : null,
	);
	/** The record the action works on is no longer in the status. */
	const recordMissing = computed(
		() => isRecordKind && phase.value !== 'choosing' && !liveRecordNeed.value,
	);

	const needs = computed<ConfirmationNeed[]>(() => {
		if (!preview.value) return [];
		const confirmable = outcome.value === 'confirm' || outcome.value === 'ok';
		if (!confirmable) return [];
		const fromChecks =
			outcome.value === 'confirm'
				? requiredConfirmations(preview.value.checks)
				: [];
		return liveRecordNeed.value
			? [...fromChecks, liveRecordNeed.value]
			: fromChecks;
	});
	/** `blocked`: confirmations that will be asked once the blocking checks pass. Information only. */
	const pendingConfirmations = computed(() =>
		outcome.value === 'blocked' && preview.value
			? requiredConfirmations(preview.value.checks)
			: [],
	);
	const blockers = computed(() =>
		preview.value ? blockingChecks(preview.value.checks) : [],
	);

	const expectedName = computed(() => {
		if (base.kind === 'resolve') return winner.value;
		// The choice is typed against the datacenter the kept record makes active.
		if (base.kind === 'chooseRecord') {
			return resourceId(chosen.value?.active_datacenter);
		}
		return base.datacenter ?? targetName ?? '';
	});
	const typedNameRequired = computed(() => {
		if (isAlwaysTyped(base.kind)) return true;
		if (base.kind === 'repoint') {
			return needs.value.some((need) => need.field === 'max_discard_bytes');
		}
		if (base.kind === 'resume') {
			return (
				preview.value?.mode === 'FORCED' ||
				needs.value.some((need) => need.field === 'isolation')
			);
		}
		return false;
	});
	const typedNameOk = computed(
		() =>
			!typedNameRequired.value ||
			(expectedName.value !== '' && typed.value.trim() === expectedName.value),
	);

	const allAccepted = computed(() =>
		needs.value.every((need) => accepted.value.includes(need.field)),
	);
	const canSubmit = computed(
		() =>
			phase.value === 'ready' &&
			!operationFinal.value &&
			!missingEtag.value &&
			(outcome.value === 'ok' || outcome.value === 'confirm') &&
			blockers.value.length === 0 &&
			!recordMissing.value &&
			allAccepted.value &&
			typedNameOk.value,
	);

	const begin = (next: DialogPhase) => {
		controller?.abort();
		controller = new AbortController();
		sequence += 1;
		phase.value = next;
		refusal.value = null;
		return { id: sequence, signal: controller.signal };
	};

	// What the operator saw when ticking a confirmation: only that is ever sent.
	const acceptedSignature = new Map<ConfirmationField, string>();

	const setAccepted = (field: ConfirmationField, value: boolean) => {
		const rest = accepted.value.filter((item) => item !== field);
		const need = needs.value.find((item) => item.field === field);
		if (value && need) acceptedSignature.set(field, needSignature(need));
		else acceptedSignature.delete(field);
		accepted.value = value && need ? [...rest, field] : rest;
	};

	/**
	 * Shows a new preview. A confirmation whose facts differ from what the
	 * operator accepted is dropped, so the amount sent is never larger than the
	 * one shown at the tick; the operator is told that the facts changed.
	 */
	const replacePreview = (next: Preview, forceConfirm = false) => {
		const before = preview.value
			? requiredConfirmations(preview.value.checks)
			: null;
		const after = requiredConfirmations(next.checks);
		const afterSignature = new Map(
			after.map((need) => [need.field, needSignature(need)]),
		);
		// A record confirmation is not in the checks: its facts are watched on their own.
		const kept = accepted.value.filter(
			(field) =>
				RECORD_FIELDS.includes(field) ||
				(afterSignature.has(field) &&
					afterSignature.get(field) === acceptedSignature.get(field)),
		);
		for (const field of accepted.value) {
			if (!kept.includes(field)) acceptedSignature.delete(field);
		}
		const changed =
			before !== null &&
			(kept.length !== accepted.value.length ||
				after.some((need) => {
					const was = before.find((item) => item.field === need.field);
					return !was || needSignature(was) !== needSignature(need);
				}));
		accepted.value = kept;
		factsChanged.value = changed || factsChanged.value;
		preview.value = next;
		if (outcome.value === 'ok' || outcome.value === 'confirm') {
			const blocked = blockingChecks(next.checks).some(
				(check) => check.effect === 'BLOCK',
			);
			if (blocked) outcome.value = 'blocked';
			else outcome.value = after.length || forceConfirm ? 'confirm' : 'ok';
		}
	};

	/**
	 * `sent`: the confirmation fields the refused real call carried. Only a record
	 * confirmation that was sent and refused means the records changed under the
	 * operator; a dry run carries none and is told what to confirm.
	 */
	const refuse = (error: unknown, sent: ReadonlySet<string> = new Set()) => {
		const api = getApiError(error);
		const fromPreflight = previewOfPreflight(api?.preflight);
		if (api?.id === 'dcctl.confirmation.required' && fromPreflight) {
			outcome.value = 'confirm';
			replacePreview(fromPreflight, true);
			// The server does not hold the records the operator accepted: show the new status and ask again.
			const refused = fromPreflight.checks
				.filter((item) => item.result === 'FAIL' && item.effect === 'CONFIRM')
				.map((item) => item.confirmation as ConfirmationField)
				.filter((field) => RECORD_FIELDS.includes(field) && sent.has(field));
			if (refused.length) {
				for (const field of refused) acceptedSignature.delete(field);
				accepted.value = accepted.value.filter(
					(field) => !refused.includes(field),
				);
				factsChanged.value = true;
				void statusStore.refresh();
			}
		} else if (api?.id === 'dcctl.preflight.failed') {
			outcome.value = 'blocked';
			if (fromPreflight) replacePreview(fromPreflight);
			refusal.value = { error, api };
		} else {
			// Another refusal, with the plan when the server sent one.
			if (fromPreflight) replacePreview(fromPreflight);
			refusal.value = { error, api };
		}
		phase.value = 'ready';
	};

	// A refusal that is not about confirmations or checks ends the dry run as `refused`.
	const isRefusedPreflight = (error: unknown) => {
		const id = getApiError(error)?.id;
		return (
			id === 'dcctl.confirmation.required' || id === 'dcctl.preflight.failed'
		);
	};

	/** What the operator ticked and typed was about another version. */
	const dropConfirmations = () => {
		accepted.value = [];
		acceptedSignature.clear();
		typed.value = '';
	};

	/** Another version of the operation: what the operator accepted was about the old one. */
	const adopt = (next: Operation) => {
		shown.value = next;
		operationChanged.value = true;
		dropConfirmations();
		preview.value = null;
		outcome.value = null;
		factsChanged.value = false;
	};

	/** `true` when `next` is a version the dialog does not have and that is not older than the shown one. */
	const isNewer = (next: Operation | undefined): next is Operation =>
		!!next?.etag &&
		next.etag !== shown.value?.etag &&
		!(shown.value && isOlderOperation(next, shown.value));

	/**
	 * Automatic dry runs left for one action of the operator. A 409 spends one;
	 * two instances that answer with different copies would otherwise keep the
	 * dialog asking.
	 */
	let recheckBudget = 1;

	/**
	 * The server holds another version of the operation. Shows it, from the
	 * error or, without one, from a read, and checks again once; the action is
	 * never sent again on its own.
	 */
	const etagMismatch = async (
		error: unknown,
		api: ApiError | null,
		id: number,
		signal: AbortSignal,
	) => {
		const stop = (readError?: string) => {
			dropConfirmations();
			outcome.value = 'refused';
			refuse(error);
			if (readError && refusal.value) refusal.value.readError = readError;
		};
		let current = api?.operation;
		if (!current) {
			try {
				current = await getOperationService().getOperation(
					base.operation ?? '',
					{ signal },
				);
			} catch (reread) {
				if (id !== sequence || isCancel(reread)) return;
				if (isUnauthorized(reread)) return;
				stop(apiErrorMessage(reread));
				return;
			}
			if (id !== sequence) return;
		}
		// Nothing newer to show, or the one automatic dry run is spent: the operator decides.
		if (!isNewer(current) || recheckBudget <= 0) {
			stop();
			return;
		}
		recheckBudget -= 1;
		adopt(current);
		await runCheck();
	};

	const runCheck = async () => {
		if (operationFinal.value || missingEtag.value) {
			begin('ready');
			preview.value = null;
			outcome.value = null;
			return;
		}
		const { id, signal } = begin('checking');
		factsChanged.value = false;
		try {
			const operation = await callAction(
				target(),
				{ validate_only: true, request_id: requestId },
				signal,
			);
			if (id !== sequence) return;
			outcome.value = 'ok';
			replacePreview(previewOfOperation(operation), isRecordKind);
			phase.value = 'ready';
		} catch (error) {
			if (id !== sequence || isCancel(error)) return;
			// A 401 opens the login form; the dialog goes away with the page.
			if (isUnauthorized(error)) return;
			if (getApiError(error)?.id === 'dcctl.etag.mismatch') {
				await etagMismatch(error, getApiError(error), id, signal);
				return;
			}
			if (!isRefusedPreflight(error)) outcome.value = 'refused';
			refuse(error);
		}
	};

	/** The operator asks for a dry run: the automatic ones start over. */
	const check = () => {
		recheckBudget = 1;
		return runCheck();
	};

	/** The page showed another version while the call ran, or the dialog could not follow it. */
	const catchUp = () => {
		const next = watched?.();
		if (!isOperationKind || !isNewer(next)) return false;
		adopt(next);
		void runCheck();
		return true;
	};

	const submit = async () => {
		if (!canSubmit.value) return;
		recheckBudget = 1;
		const { id, signal } = begin('submitting');
		const confirmation = buildConfirmation(
			needs.value,
			new Set(accepted.value),
		);
		const sent = new Set(Object.keys(confirmation ?? {}));
		try {
			const operation = await callAction(
				target(),
				{
					validate_only: false,
					confirmation,
					request_id: requestId,
				},
				signal,
			);
			if (id !== sequence) return;
			result.value = operation;
			phase.value = 'done';
		} catch (error) {
			if (id !== sequence || isCancel(error)) return;
			if (isUnauthorized(error)) return;
			if (getApiError(error)?.id === 'dcctl.etag.mismatch') {
				await etagMismatch(error, getApiError(error), id, signal);
				return;
			}
			// The re-check under the lock answers with its one check and no plan: look again in full, once.
			if (isNarrowCopiesRefusal(error) && recheckBudget > 0) {
				recheckBudget -= 1;
				await runCheck();
				return;
			}
			refuse(error, sent);
			catchUp();
		}
	};

	/** `resolve`: the winner is part of the request, so the dry run starts over for it. */
	const chooseWinner = (datacenter: string) => {
		winner.value = datacenter;
		typed.value = '';
		accepted.value = [];
		acceptedSignature.clear();
		preview.value = null;
		factsChanged.value = false;
		requestId = newRequestId();
		return runCheck();
	};

	/** `chooseRecord`: the payload is part of the request, so the dry run starts over for it. */
	const chooseRecord = (record: StateRecord) => {
		chosen.value = record;
		typed.value = '';
		accepted.value = [];
		acceptedSignature.clear();
		preview.value = null;
		factsChanged.value = false;
		requestId = newRequestId();
		return runCheck();
	};

	// The status is polled: what was accepted holds only while the records are the same.
	watch(
		() => (liveRecordNeed.value ? needSignature(liveRecordNeed.value) : ''),
		(signature) => {
			for (const field of RECORD_FIELDS) {
				if (!accepted.value.includes(field)) continue;
				if (acceptedSignature.get(field) === signature) continue;
				accepted.value = accepted.value.filter((item) => item !== field);
				acceptedSignature.delete(field);
				factsChanged.value = true;
			}
		},
	);

	// The page's operation moved on while the dialog is open: start over for it.
	watch(
		() => watched?.(),
		(next) => {
			if (!isNewer(next)) return;
			if (phase.value === 'submitting' || phase.value === 'done') return;
			adopt(next);
			void runCheck();
		},
	);

	const dispose = () => {
		sequence += 1;
		controller?.abort();
	};
	onScopeDispose(dispose);

	return {
		phase,
		preview,
		outcome,
		refusal,
		needs,
		pendingConfirmations,
		blockers,
		accepted,
		setAccepted,
		typed,
		typedNameRequired,
		expectedName,
		winner,
		chosen,
		recordMissing,
		factsChanged,
		shown,
		operationChanged,
		operationFinal,
		missingEtag,
		result,
		canSubmit,
		check,
		submit,
		chooseWinner,
		chooseRecord,
		dispose,
	};
};
