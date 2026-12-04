import type {
	WebitelDcctlV1Check as Check,
	WebitelDcctlV1Confirmation as Confirmation,
	WebitelDcctlV1OperationMode as Mode,
	WebitelDcctlV1Operation as Operation,
	WebitelDcctlV1Preflight as Preflight,
	WebitelDcctlV1StateRecord as StateRecord,
	WebitelDcctlV1OperationStep as Step,
	WebitelDcctlV1VoterRef as VoterRef,
} from '@/api/gen/_models';

import { payloadText } from './stateRecords';

/** What a dry run shows: the checks, the plan and the write mode. */
export interface Preview {
	checks: Check[];
	steps: Step[];
	mode?: Mode;
}

export type ConfirmationField = keyof Confirmation;

/** One confirmation the operator must give, with the checks that ask for it. */
export interface ConfirmationNeed {
	field: ConfirmationField;
	checks: Check[];
	/**
	 * `discarded_records`, `reseed_record`: the records the operator saw, as
	 * the status returned them. This is what is sent.
	 */
	records?: StateRecord[];
	/** `max_discard_bytes`: the amount the dry run shows; this is the bound that is sent. */
	bytes?: string;
	/**
	 * `lost_voters`: the voters of `Check.lost_voters`, each once. This is
	 * exactly what is sent.
	 */
	voters?: VoterRef[];
	/**
	 * `unread_operation_copies`: the datacenters of `Check.unread_operation_copies`,
	 * each once. This is exactly what is sent.
	 */
	copies?: string[];
}

const KNOWN_FIELDS: readonly ConfirmationField[] = [
	'isolation',
	'not_max_lsn',
	'max_discard_bytes',
	'discarded_records',
	'reseed_record',
	'lost_voters',
	'unread_operation_copies',
];

/** Confirmations about records: not raised by a check, the dialog asks for them from the status. */
export const RECORD_FIELDS: readonly ConfirmationField[] = [
	'discarded_records',
	'reseed_record',
];

const isConfirmationField = (value: unknown): value is ConfirmationField =>
	KNOWN_FIELDS.includes(value as ConfirmationField);

/** Preview from a successful dry run (`200`, an operation without a name). */
export const previewOfOperation = (
	operation: Pick<Operation, 'checks' | 'steps' | 'mode'>,
): Preview => ({
	checks: [...(operation.checks ?? [])],
	steps: [...(operation.steps ?? [])],
	mode: operation.mode,
});

/** Preview from the `preflight` of a refusal. */
export const previewOfPreflight = (
	preflight: Preflight | undefined,
): Preview | null =>
	preflight
		? {
				checks: [...(preflight.checks ?? [])],
				steps: [...(preflight.steps ?? [])],
				mode: preflight.mode,
			}
		: null;

/** Checks by importance: failures first, then warnings, the rest (passed, skipped, informational) last. */
export const groupChecks = (checks: readonly Check[]) => ({
	fail: checks.filter((check) => check.result === 'FAIL'),
	warn: checks.filter((check) => check.result === 'WARN'),
	rest: checks.filter(
		(check) => check.result !== 'FAIL' && check.result !== 'WARN',
	),
});

/**
 * The amount of WAL a `max_discard_bytes` check would discard, in its facts:
 * `divergence_bytes` for a diverged datacenter, `lag_bytes` for a failover
 * candidate. The API has no field for it. `null` when the facts do not say,
 * and no bound covers an amount that is not known.
 */
export const discardBytes = (check: Check): string | null => {
	const facts = check.facts ?? {};
	const value = facts.divergence_bytes ?? facts.lag_bytes;
	if (typeof value === 'number' && Number.isFinite(value) && value >= 0) {
		return String(Math.trunc(value));
	}
	if (typeof value === 'string' && /^\d+$/.test(value)) return value;
	return null;
};

const voterKey = (voter: VoterRef): string =>
	JSON.stringify([voter.type ?? null, voter.datacenter ?? '']);

const voterSet = (check: Check): string =>
	JSON.stringify([...new Set((check.lost_voters ?? []).map(voterKey))].sort());

/**
 * The voters of a `lost_voters` check, each once, in the order the check lists
 * them.
 */
export const lostVoters = (check: Check): VoterRef[] => {
	const seen = new Map<string, VoterRef>();
	for (const voter of check.lost_voters ?? []) {
		if (!seen.has(voterKey(voter))) seen.set(voterKey(voter), voter);
	}
	return [...seen.values()];
};

/**
 * The server requires the confirmation to equal the set of each check, so one
 * confirmation covers the checks only when they all carry the same non-empty
 * set.
 */
const lostVotersAgree = (checks: readonly Check[]): boolean =>
	checks.every(
		(check) =>
			!!check.lost_voters?.length && voterSet(check) === voterSet(checks[0]),
	);

const copySet = (check: Check): string =>
	JSON.stringify([...new Set(check.unread_operation_copies ?? [])].sort());

/** The datacenters of an `unread_operation_copies` check, each once, in the order the check lists them. */
export const unreadCopies = (check: Check): string[] => [
	...new Set(check.unread_operation_copies ?? []),
];

/** As for `lost_voters`: one confirmation covers the checks only when they all carry the same non-empty set. */
const unreadCopiesAgree = (checks: readonly Check[]): boolean =>
	checks.every(
		(check) =>
			!!check.unread_operation_copies?.length &&
			copySet(check) === copySet(checks[0]),
	);

const unreadCopyChecks = (checks: readonly Check[]): Check[] =>
	checks.filter(
		(check) =>
			isConfirmCheck(check) && check.confirmation === 'unread_operation_copies',
	);

const lostVoterChecks = (checks: readonly Check[]): Check[] =>
	checks.filter(
		(check) => isConfirmCheck(check) && check.confirmation === 'lost_voters',
	);

const isConfirmCheck = (check: Check): boolean =>
	check.effect === 'CONFIRM' &&
	check.result === 'FAIL' &&
	isConfirmationField(check.confirmation);

/**
 * Confirmations the operator can give: failed checks with `effect=confirm`,
 * grouped by the confirmation field. A `max_discard_bytes` check without a
 * known amount cannot be confirmed (the server blocks on it) and is left out;
 * so are `lost_voters` and `unread_operation_copies` checks without voters or
 * datacenters, or with different sets.
 */
export const requiredConfirmations = (
	checks: readonly Check[],
): ConfirmationNeed[] => {
	const needs = new Map<ConfirmationField, ConfirmationNeed>();
	for (const check of checks.filter(isConfirmCheck)) {
		const field = check.confirmation as ConfirmationField;
		if (RECORD_FIELDS.includes(field)) continue;
		const bytes = field === 'max_discard_bytes' ? discardBytes(check) : null;
		if (field === 'max_discard_bytes' && bytes === null) continue;
		if (field === 'lost_voters' || field === 'unread_operation_copies')
			continue;
		const need = needs.get(field) ?? { field, checks: [] };
		need.checks.push(check);
		if (bytes !== null) {
			// One bound covers every check of the field: the largest amount.
			need.bytes =
				need.bytes === undefined || BigInt(bytes) > BigInt(need.bytes)
					? bytes
					: need.bytes;
		}
		needs.set(field, need);
	}
	const lost = lostVoterChecks(checks);
	if (lost.length && lostVotersAgree(lost)) {
		needs.set('lost_voters', {
			field: 'lost_voters',
			checks: lost,
			voters: lostVoters(lost[0]),
		});
	}
	const unread = unreadCopyChecks(checks);
	if (unread.length && unreadCopiesAgree(unread)) {
		needs.set('unread_operation_copies', {
			field: 'unread_operation_copies',
			checks: unread,
			copies: unreadCopies(unread[0]),
		});
	}
	return [...needs.values()];
};

/**
 * What the operator accepts with a confirmation: the amount for a bound, the
 * detail and facts of the checks otherwise. A new signature means other facts.
 */
export const needSignature = (need: ConfirmationNeed): string =>
	JSON.stringify([
		need.field,
		need.bytes ?? null,
		// Display-only fields of a record (update time, voters) are not what the operator accepts.
		need.records?.map(payloadText).sort() ?? null,
		need.voters?.map(voterKey).sort() ?? null,
		need.copies ? [...need.copies].sort() : null,
		need.checks.map((check) => [check.id, check.detail, check.facts ?? null]),
	]);

/**
 * Failed checks that no confirmation accepts: they reject the action. A check
 * that asks for a record confirmation is not one: the dialog asks for it.
 */
export const blockingChecks = (checks: readonly Check[]): Check[] =>
	checks.filter(
		(check) =>
			check.result === 'FAIL' &&
			(check.effect === 'BLOCK' ||
				(check.effect === 'CONFIRM' &&
					(!isConfirmationField(check.confirmation) ||
						(check.confirmation === 'max_discard_bytes' &&
							discardBytes(check) === null) ||
						(check.confirmation === 'lost_voters' &&
							!lostVotersAgree(lostVoterChecks(checks))) ||
						(check.confirmation === 'unread_operation_copies' &&
							!unreadCopiesAgree(unreadCopyChecks(checks)))))),
	);

/** The `confirmation` of the request: the accepted fields, with the bound for the amount. */
export const buildConfirmation = (
	needs: readonly ConfirmationNeed[],
	accepted: ReadonlySet<ConfirmationField>,
): Confirmation | undefined => {
	const confirmation: Confirmation = {};
	for (const need of needs) {
		if (!accepted.has(need.field)) continue;
		if (need.field === 'isolation') confirmation.isolation = true;
		else if (need.field === 'discarded_records') {
			if (need.records) confirmation.discarded_records = need.records;
		} else if (need.field === 'reseed_record') {
			if (need.records?.[0]) confirmation.reseed_record = need.records[0];
		} else if (need.field === 'not_max_lsn') confirmation.not_max_lsn = true;
		else if (need.field === 'lost_voters') {
			if (need.voters?.length) confirmation.lost_voters = need.voters;
		} else if (need.field === 'unread_operation_copies') {
			if (need.copies?.length) {
				confirmation.unread_operation_copies = need.copies;
			}
		} else if (need.field === 'max_discard_bytes' && need.bytes !== undefined) {
			confirmation.max_discard_bytes = need.bytes;
		}
	}
	return Object.keys(confirmation).length ? confirmation : undefined;
};
