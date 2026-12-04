import { HttpResponse, http } from 'msw';

import type {
	WebitelDcctlV1Error as ApiError,
	WebitelDcctlV1Check as Check,
	WebitelDcctlV1Confirmation as Confirmation,
	WebitelDcctlV1Operation as Operation,
	WebitelDcctlV1Preflight as Preflight,
	WebitelDcctlV1OperationStep as Step,
	WebitelDcctlV1VoterRef as VoterRef,
} from '@/api/gen/_models';
import type { ActionKind } from '@/utils/actionAvailability';
import {
	currentEtag,
	resetMockOperationWrites,
	writeMockOperation,
} from './operationEtag';
import { buildOperation, MOCK_OPERATION_IDS } from './operationVariants';

/*
 * The action endpoints are mocked from the contract: the server answers a
 * dry run (`validate_only`) with an operation without a name, a refusal with
 * an `Error` body. The variant picks the story; `?action=<name>` selects it.
 */
export const ACTION_VARIANTS = [
	'ok',
	'confirmation',
	'confirmation-grew',
	'preflight-failed',
	'lock-busy',
	'lock-busy-grew',
	'preflight-failed-real',
	'not-interrupted',
	'operation-running',
	'unavailable',
	'invalid',
	'not-implemented',
	'not-implemented-empty',
	'record-confirmation-required',
	'record-confirmation-dry-run',
	'lost-voters',
	'lost-voters-stretch',
	'lost-voters-changed',
	'unread-copies',
	'unread-copies-changed',
	'unread-copies-and-voters',
	'copy-undecodable',
	'unread-copies-narrow',
	'unread-copies-status',
	'etag-mismatch',
	'etag-mismatch-stale',
	'etag-mismatch-final',
	'etag-mismatch-no-operation',
	'etag-mismatch-same',
] as const;

export type ActionVariant = (typeof ACTION_VARIANTS)[number];

let selected: ActionVariant = 'ok';

/** `lock-busy-grew`: the first dry run shows the small amount, every later check the large one. */
let dryRuns = 0;

export const setActionVariant = (variant: ActionVariant) => {
	selected = variant;
	dryRuns = 0;
	unreadStatus = 'unreachable';
	narrowRefused = false;
	resetMockOperationWrites();
};

export const isActionVariant = (value: unknown): value is ActionVariant =>
	ACTION_VARIANTS.includes(value as ActionVariant);

/** Picks the variant from `?action=<name>` of the page URL; unknown names are ignored. */
export const selectActionVariantFromUrl = (search: string) => {
	const value = new URLSearchParams(search).get('action');
	if (isActionVariant(value)) selected = value;
};

/** Amount the divergence check shows in a dry run, and the amount the real call finds when `confirmation-grew`. */
export const MOCK_DISCARD_BYTES = 1024;
export const MOCK_DISCARD_BYTES_GREW = 2048;
export const MOCK_DISCARD_BYTES_HUGE = 5_000_000_000;

const NEW_OPERATION = `operations/${MOCK_OPERATION_IDS.progress}`;

const PLAN: readonly Step[] = [
	{ type: 'APPS_PREFLIGHT', state: 'PENDING' },
	{
		index: 1,
		type: 'APPS_STOP',
		stage: 1,
		datacenter: 'datacenters/dc_a',
		state: 'PENDING',
	},
	{
		index: 2,
		type: 'PATRONI_PROMOTE',
		datacenter: 'datacenters/dc_b',
		state: 'PENDING',
	},
	{ index: 3, type: 'GENERATION', state: 'PENDING', point_of_no_return: true },
	{
		index: 4,
		type: 'APPS_START',
		stage: 1,
		datacenter: 'datacenters/dc_b',
		state: 'PENDING',
	},
	{ index: 5, type: 'VERIFY', state: 'PENDING' },
];

const passing: Check[] = [
	{
		id: 'coord.lock_free',
		result: 'PASS',
		effect: 'BLOCK',
		detail: 'no operation holds the lock',
	},
	{
		id: 'coord.no_operation',
		result: 'PASS',
		effect: 'BLOCK',
		detail: 'no operation is running',
	},
	{
		id: 'coord.quorum',
		result: 'WARN',
		effect: 'WARN_ONLY',
		detail: '1 of 3 voters does not answer',
		facts: { reachable: 2, total: 3 },
	},
];

const BYTES_KINDS: readonly ActionKind[] = ['failover', 'demote', 'repoint'];
const NO_ISOLATION_KINDS: readonly ActionKind[] = [
	'demote',
	'repoint',
	'chooseRecord',
	'reseed',
];

const isolationCheck: Check = {
	id: 'coord.isolation',
	result: 'FAIL',
	effect: 'CONFIRM',
	confirmation: 'isolation',
	datacenter: 'datacenters/dc_a',
	detail: 'dc_a does not answer: its isolation is not known',
	facts: {
		reachable: false,
		last_known_state: 'ACTIVE',
		last_known_time: '2026-11-26T09:59:30Z',
	},
};

const divergenceCheck = (bytes: number): Check => ({
	id: 'patroni.divergence',
	result: 'FAIL',
	effect: 'CONFIRM',
	confirmation: 'max_discard_bytes',
	datacenter: 'datacenters/dc_a',
	detail: `dc_a diverged, a rewind discards ${bytes} bytes`,
	facts: {
		known: true,
		diverged: true,
		timeline: 7,
		divergence_lsn: '0/5000060',
		divergence_bytes: bytes,
	},
});

const confirmChecks = (kind: ActionKind, bytes: number): Check[] => [
	...(NO_ISOLATION_KINDS.includes(kind) ? [] : [isolationCheck]),
	...(BYTES_KINDS.includes(kind) ? [divergenceCheck(bytes)] : []),
];

const preflight = (checks: Check[], mode: Preflight['mode']): Preflight => ({
	checks,
	steps: [...PLAN],
	mode,
});

const errorBody = (
	status: number,
	statusText: string,
	body: Pick<ApiError, 'id' | 'detail'> & Partial<ApiError>,
) =>
	HttpResponse.json({ code: status, status: statusText, ...body }, { status });

const confirmationRequired = (kind: ActionKind, bytes: number) => {
	const checks = [...passing, ...confirmChecks(kind, bytes)];
	return errorBody(400, 'Bad Request', {
		id: 'dcctl.confirmation.required',
		detail: 'the action needs confirmations',
		preflight: preflight(checks, 'FORCED'),
		violations: confirmChecks(kind, bytes).map((check) => ({
			type: 'confirmation',
			subject: check.confirmation,
			description: check.detail,
		})),
	});
};

/** The server adds the full preflight to every refusal of a preflight, not only to the two that are about it. */
const withPreflight = (
	kind: ActionKind,
	bytes: number,
	failing: Check,
): Preflight =>
	preflight(
		[
			...passing.filter((c) => c.id !== failing.id),
			failing,
			...confirmChecks(kind, bytes),
		],
		'QUORUM',
	);

const lockBusyPreflight = (kind: ActionKind, bytes: number) =>
	withPreflight(kind, bytes, {
		id: 'coord.lock_free',
		result: 'FAIL',
		effect: 'BLOCK',
		detail: 'dcctl-b1 holds the lock',
		facts: { holder: 'dcctl-b1' },
	});

const recordConfirmationRequired = (kind: ActionKind) => {
	const field = kind === 'reseed' ? 'reseed_record' : 'discarded_records';
	const failing: Check = {
		id: 'coord.records_confirmed',
		result: 'FAIL',
		effect: 'CONFIRM',
		confirmation: field,
		detail: 'the voters hold other records than the confirmation lists',
	};
	return errorBody(400, 'Bad Request', {
		id: 'dcctl.confirmation.required',
		detail: 'the action needs confirmations',
		preflight: preflight([...passing, failing], 'QUORUM'),
		violations: [
			{ type: 'confirmation', subject: field, description: failing.detail },
		],
	});
};

/** Voters of the stories: a datacenter with the arbiter; the Consul of stretch; the set `lost-voters-changed` finds later. */
const LOST_DATACENTER: VoterRef[] = [
	{ type: 'DATACENTER', datacenter: 'datacenters/dc_b' },
	{ type: 'ARBITER' },
];
const LOST_STRETCH: VoterRef[] = [{ type: 'DATACENTER' }];
const LOST_OTHER: VoterRef[] = [
	{ type: 'DATACENTER', datacenter: 'datacenters/dc_b' },
	{ type: 'DATACENTER', datacenter: 'datacenters/dc_c' },
	{ type: 'ARBITER' },
];

const voterKey = (voter: VoterRef) =>
	`${voter.type ?? ''}|${voter.datacenter ?? ''}`;

/** The server compares by `type` and `datacenter`, in any order, with no duplicates. */
const sameVoters = (given: VoterRef[] | undefined, wanted: VoterRef[]) => {
	const keys = (given ?? []).map(voterKey);
	return (
		keys.length === wanted.length &&
		new Set(keys).size === keys.length &&
		wanted.every((voter) => keys.includes(voterKey(voter)))
	);
};

const lostVotersRequired = (voters: VoterRef[]) => {
	const failing: Check = {
		id: 'op.generation_determined',
		result: 'FAIL',
		effect: 'CONFIRM',
		confirmation: 'lost_voters',
		lost_voters: voters,
		detail: 'a voter that does not answer may hold the write',
	};
	return errorBody(400, 'Bad Request', {
		id: 'dcctl.confirmation.required',
		detail: 'the action needs confirmations',
		preflight: preflight([...passing, failing], 'QUORUM'),
		violations: [
			{
				type: 'confirmation',
				subject: 'lost_voters',
				description: failing.detail,
			},
		],
	});
};

/** Datacenters whose copy of the operation is not read: the stories; the set `unread-copies-changed` finds later. */
const UNREAD_COPIES = ['datacenters/dc_c'];
const UNREAD_COPIES_OTHER = ['datacenters/dc_b', 'datacenters/dc_c'];

/** The server compares the sets, in any order, with no duplicates. */
const sameCopies = (given: string[] | undefined, wanted: string[]) =>
	(given ?? []).length === wanted.length &&
	new Set(given).size === wanted.length &&
	wanted.every((copy) => given?.includes(copy));

const names = (copies: string[]) =>
	copies.map((copy) => copy.replace('datacenters/', ''));

/** How the unread copies are not read: `unread-copies-status` changes it with the same set. */
let unreadStatus = 'unreachable';

/** `unread-copies-narrow`: the real call was refused once under the lock; later dry runs find the other set. */
let narrowRefused = false;

const unreadCopiesCheck = (copies: string[]): Check => ({
	id: 'op.copies_read',
	result: 'FAIL',
	effect: 'CONFIRM',
	confirmation: 'unread_operation_copies',
	unread_operation_copies: copies,
	detail: `dcctl/op copy of ${names(copies)} is not read and may hold a newer change of the operation, which the etag cannot see: retry once they answer, or confirm exactly them in unread_operation_copies`,
	facts: {
		unread: names(copies),
		statuses: Object.fromEntries(
			names(copies).map((name) => [name, unreadStatus]),
		),
	},
});

const lostVotersCheck = (voters: VoterRef[]): Check => ({
	id: 'op.generation_determined',
	result: 'FAIL',
	effect: 'CONFIRM',
	confirmation: 'lost_voters',
	lost_voters: voters,
	detail: 'a voter that does not answer may hold the write',
});

/** The refusal lists every confirmation that is missing or does not equal the set, as the server does. */
const copiesRequired = (copies: string[], voters?: VoterRef[]) => {
	const failing = [
		...(voters ? [lostVotersCheck(voters)] : []),
		unreadCopiesCheck(copies),
	];
	return errorBody(400, 'Bad Request', {
		id: 'dcctl.confirmation.required',
		detail: 'the action needs confirmations',
		preflight: preflight([...passing, ...failing], 'QUORUM'),
		violations: failing.map((check) => ({
			type: 'confirmation',
			subject: check.confirmation,
			description: check.detail,
		})),
	});
};

/**
 * A resume with a copy that cannot be decoded: it may hold another operation, so the
 * resume is refused as running, with no operation to open and nothing to confirm.
 */
const copyUndecodable = (kind: ActionKind) => {
	if (kind !== 'resume') return copiesRequired(UNREAD_COPIES);
	const blocker: Check = {
		id: 'coord.no_other_operation',
		result: 'FAIL',
		effect: 'BLOCK',
		detail:
			'dcctl/op in dc_c cannot be read and may hold another operation: invalid',
		facts: { kv: 'dc_c', reason: 'invalid' },
	};
	const skipped: Check = {
		id: 'op.copies_read',
		result: 'SKIP',
		effect: 'CONFIRM',
		confirmation: 'unread_operation_copies',
		detail:
			'another operation may be in a copy of dcctl/op, which refuses the resume first',
	};
	return errorBody(400, 'Bad Request', {
		id: 'dcctl.operation.running',
		detail: 'a copy of dcctl/op may hold another operation',
		preflight: preflight([...passing, blocker, skipped], 'QUORUM'),
	});
};

/** The refusal of the check under the lock: only `op.copies_read`, no plan, no mode. */
const narrowCopiesRefusal = (copies: string[]) =>
	errorBody(400, 'Bad Request', {
		id: 'dcctl.confirmation.required',
		detail: 'the action needs confirmations',
		preflight: { checks: [unreadCopiesCheck(copies)], steps: [] },
		violations: [
			{
				type: 'confirmation',
				subject: 'unread_operation_copies',
				description: 'the unread copies are not the ones confirmed',
			},
		],
	});

const preflightFailed = (kind: ActionKind) => {
	const blocker: Check = {
		id: 'patroni.target_lag',
		result: 'FAIL',
		effect: 'BLOCK',
		datacenter: 'datacenters/dc_b',
		detail: 'dc_b lags 52428800 bytes, more than 16777216',
		facts: { lag_bytes: 52428800, limit_bytes: 16777216 },
	};
	const checks = [...passing, blocker, ...confirmChecks(kind, 4096)];
	return errorBody(400, 'Bad Request', {
		id: 'dcctl.preflight.failed',
		detail: 'the checks of the action failed',
		preflight: preflight(checks, 'QUORUM'),
		violations: [
			{
				type: 'check',
				subject: blocker.id,
				description: blocker.detail,
			},
			...confirmChecks(kind, 4096).map((check) => ({
				type: 'confirmation',
				subject: check.confirmation,
				description: check.detail,
			})),
		],
	});
};

const succeeded = (
	kind: ActionKind,
	validateOnly: boolean,
	operationId: string | undefined,
	confirmation: Confirmation | undefined,
	mode: Operation['mode'],
) => {
	// A dry run has what `answer.DryRun` gives: checks, steps and mode, no name, type or state.
	const preview: Operation = { mode, checks: [...passing], steps: [...PLAN] };
	if (validateOnly) return HttpResponse.json(preview);
	const base: Operation = {
		...preview,
		type: 'SWITCH',
		state: 'RUNNING',
		etag: 'etag-3',
	};
	if (kind === 'abandon') {
		return HttpResponse.json({
			...base,
			name: `operations/${operationId}`,
			state: 'ABANDONED',
		});
	}
	return HttpResponse.json({
		...base,
		name: kind === 'resume' ? `operations/${operationId}` : NEW_OPERATION,
		confirmation,
	});
};

/** Confirmations cover the amount the story shows: the bound is at least the fact. */
const confirmed = (
	kind: ActionKind,
	confirmation: Confirmation | undefined,
	bytes: number,
): boolean => {
	const needsIsolation = !NO_ISOLATION_KINDS.includes(kind);
	if (needsIsolation && !confirmation?.isolation) return false;
	if (BYTES_KINDS.includes(kind)) {
		return Number(confirmation?.max_discard_bytes ?? -1) >= bytes;
	}
	return true;
};

/**
 * The server answers a call that carries another etag than the operation has
 * with the operation as it is now, in the dry run too. The error has the
 * operation and no state in its metadata.
 */
const etagMismatch = (operationId: string, withOperation = true) => {
	const current = buildOperation(operationId);
	return errorBody(409, 'Conflict', {
		id: 'dcctl.etag.mismatch',
		detail: 'the operation changed since it was read',
		metadata: { operation: `operations/${operationId}` },
		operation: withOperation ? current : undefined,
	});
};

const answer = async (
	kind: ActionKind,
	request: Request,
	params: Record<string, string | readonly string[] | undefined>,
) => {
	const body = (await request.json().catch(() => ({}))) as {
		validate_only?: boolean;
		confirmation?: Confirmation;
		etag?: string;
	};
	const validateOnly = body.validate_only === true;
	const operationId = params.operation ? String(params.operation) : undefined;

	switch (selected) {
		case 'etag-mismatch':
		case 'etag-mismatch-stale':
		case 'etag-mismatch-final':
		case 'etag-mismatch-no-operation':
		case 'etag-mismatch-same': {
			const id = operationId ?? '';
			// Someone else wrote the operation: before the real call, or already before the dry run (`-stale`).
			if (selected === 'etag-mismatch-stale' || !validateOnly) {
				writeMockOperation(
					id,
					selected === 'etag-mismatch-final' ? 'ABANDONED' : undefined,
				);
			}
			if (selected === 'etag-mismatch-same' && !validateOnly) {
				// A copy of the operation that still has the etag the caller sent.
				return HttpResponse.json(
					{
						code: 409,
						status: 'Conflict',
						id: 'dcctl.etag.mismatch',
						detail: 'the operation changed since it was read',
						operation: { ...buildOperation(id), etag: body.etag },
					},
					{ status: 409 },
				);
			}
			if (body.etag !== currentEtag(id)) {
				return etagMismatch(id, selected !== 'etag-mismatch-no-operation');
			}
			if (!confirmed(kind, body.confirmation, MOCK_DISCARD_BYTES)) {
				return confirmationRequired(kind, MOCK_DISCARD_BYTES);
			}
			return succeeded(
				kind,
				validateOnly,
				operationId,
				body.confirmation,
				'FORCED',
			);
		}
		// The gateway answers Unimplemented without an `Error` body: no `id`.
		case 'not-implemented':
			return HttpResponse.json(
				{ code: 12, message: 'method not implemented' },
				{ status: 501 },
			);
		case 'not-implemented-empty':
			return new HttpResponse(null, { status: 501 });
		case 'record-confirmation-dry-run':
			// The server builds the refusal before it looks at `validate_only`.
			return validateOnly
				? recordConfirmationRequired(kind)
				: succeeded(kind, false, operationId, body.confirmation, 'QUORUM');
		case 'record-confirmation-required':
			// The records changed between the dry run and the real call.
			return validateOnly
				? succeeded(kind, true, operationId, undefined, 'QUORUM')
				: recordConfirmationRequired(kind);
		case 'lost-voters':
		case 'lost-voters-stretch':
		case 'lost-voters-changed': {
			// The set the check shows; `lost-voters-changed` finds another one in the real call.
			const voters =
				selected === 'lost-voters-stretch'
					? LOST_STRETCH
					: selected === 'lost-voters-changed' && !validateOnly
						? LOST_OTHER
						: LOST_DATACENTER;
			if (!sameVoters(body.confirmation?.lost_voters, voters)) {
				return lostVotersRequired(voters);
			}
			return succeeded(
				kind,
				validateOnly,
				operationId,
				body.confirmation,
				'QUORUM',
			);
		}
		case 'unread-copies':
		case 'unread-copies-changed':
		case 'unread-copies-and-voters': {
			const copies =
				selected === 'unread-copies-changed' && !validateOnly
					? UNREAD_COPIES_OTHER
					: UNREAD_COPIES;
			const voters =
				selected === 'unread-copies-and-voters' ? LOST_DATACENTER : undefined;
			if (
				!sameCopies(body.confirmation?.unread_operation_copies, copies) ||
				(voters && !sameVoters(body.confirmation?.lost_voters, voters))
			) {
				return copiesRequired(copies, voters);
			}
			return succeeded(
				kind,
				validateOnly,
				operationId,
				body.confirmation,
				'QUORUM',
			);
		}
		case 'unread-copies-narrow': {
			// Both confirmations are asked; the lock finds another set of copies than the dry run did.
			const copies = narrowRefused ? UNREAD_COPIES_OTHER : UNREAD_COPIES;
			if (validateOnly) return copiesRequired(copies, LOST_DATACENTER);
			if (!narrowRefused) {
				narrowRefused = true;
				return narrowCopiesRefusal(UNREAD_COPIES_OTHER);
			}
			if (
				!sameCopies(body.confirmation?.unread_operation_copies, copies) ||
				!sameVoters(body.confirmation?.lost_voters, LOST_DATACENTER)
			) {
				return copiesRequired(copies, LOST_DATACENTER);
			}
			return succeeded(kind, false, operationId, body.confirmation, 'QUORUM');
		}
		case 'unread-copies-status': {
			// The same set, but the copies are not read for another reason when the real call comes.
			if (!validateOnly && unreadStatus === 'unreachable') {
				unreadStatus = 'invalid';
				return copiesRequired(UNREAD_COPIES);
			}
			if (
				validateOnly ||
				!sameCopies(body.confirmation?.unread_operation_copies, UNREAD_COPIES)
			) {
				return copiesRequired(UNREAD_COPIES);
			}
			return succeeded(kind, false, operationId, body.confirmation, 'QUORUM');
		}
		case 'copy-undecodable':
			return copyUndecodable(kind);
		case 'preflight-failed':
			return preflightFailed(kind);
		case 'preflight-failed-real':
			// The state changed between the dry run and the real call.
			return validateOnly
				? succeeded(kind, true, operationId, undefined, 'QUORUM')
				: preflightFailed(kind);
		case 'not-interrupted':
			// The operation was finished by someone else meanwhile.
			return validateOnly
				? succeeded(kind, true, operationId, undefined, 'QUORUM')
				: errorBody(400, 'Bad Request', {
						id: 'dcctl.operation.not_interrupted',
						detail: 'the operation is not interrupted',
						metadata: { operation: NEW_OPERATION, state: 'RUNNING' },
						preflight: withPreflight(kind, MOCK_DISCARD_BYTES, {
							id: 'op.interrupted',
							result: 'FAIL',
							effect: 'BLOCK',
							detail: 'the operation is RUNNING',
						}),
					});
		case 'operation-running':
			return errorBody(400, 'Bad Request', {
				id: 'dcctl.operation.running',
				detail: 'an operation is running',
				metadata: { operation: NEW_OPERATION },
				preflight: withPreflight(kind, MOCK_DISCARD_BYTES, {
					id: 'coord.no_operation',
					result: 'FAIL',
					effect: 'BLOCK',
					detail: 'an operation is running',
					facts: { operation: NEW_OPERATION },
				}),
			});
		case 'unavailable':
			return errorBody(503, 'Service Unavailable', {
				id: 'dcctl.leader.unavailable',
				detail: 'the instance that leads the action does not answer',
				metadata: { instance: 'dcctl-b1' },
				preflight: withPreflight(kind, MOCK_DISCARD_BYTES, {
					id: 'coord.leader_reachable',
					result: 'FAIL',
					effect: 'BLOCK',
					detail: 'dcctl-b1 does not answer',
				}),
			});
		case 'invalid':
			return errorBody(400, 'Bad Request', {
				id: 'dcctl.request.invalid',
				detail: 'the request is invalid',
				violations: [
					{
						type: 'field',
						subject: 'request_id',
						description: 'must be a UUID',
					},
				],
			});
		case 'lock-busy':
			if (!validateOnly) {
				return errorBody(409, 'Conflict', {
					id: 'dcctl.lock.busy',
					detail: 'the lock is held by another instance',
					metadata: {
						holder: 'dcctl-b1',
						datacenter: 'datacenters/dc_b',
						operation: NEW_OPERATION,
					},
					preflight: lockBusyPreflight(kind, MOCK_DISCARD_BYTES),
				});
			}
			return succeeded(kind, true, operationId, undefined, 'QUORUM');
		case 'lock-busy-grew': {
			if (!validateOnly) {
				return errorBody(409, 'Conflict', {
					id: 'dcctl.lock.busy',
					detail: 'the lock is held by another instance',
					metadata: { holder: 'dcctl-b1', datacenter: 'datacenters/dc_b' },
					preflight: lockBusyPreflight(kind, MOCK_DISCARD_BYTES_HUGE),
				});
			}
			dryRuns += 1;
			const found =
				dryRuns === 1 ? MOCK_DISCARD_BYTES : MOCK_DISCARD_BYTES_HUGE;
			if (!confirmed(kind, body.confirmation, found)) {
				return confirmationRequired(kind, found);
			}
			return succeeded(kind, true, operationId, body.confirmation, 'FORCED');
		}
		case 'confirmation':
		case 'confirmation-grew': {
			const found =
				selected === 'confirmation-grew' && !validateOnly
					? MOCK_DISCARD_BYTES_GREW
					: MOCK_DISCARD_BYTES;
			if (!confirmed(kind, body.confirmation, found)) {
				return confirmationRequired(kind, found);
			}
			return succeeded(
				kind,
				validateOnly,
				operationId,
				body.confirmation,
				'FORCED',
			);
		}
		default:
			return succeeded(
				kind,
				validateOnly,
				operationId,
				body.confirmation,
				'QUORUM',
			);
	}
};

const handler =
	(kind: ActionKind) =>
	({
		request,
		params,
	}: {
		request: Request;
		params: Record<string, string | readonly string[] | undefined>;
	}) =>
		answer(kind, request, params);

/** The mocked action endpoints of `DatacenterService` and `OperationService`. */
export const actionHandlers = [
	http.post('*/v1/datacenters/:dc\\:switch', handler('switch')),
	http.post('*/v1/datacenters/:dc\\:failover', handler('failover')),
	http.post('*/v1/datacenters/:dc\\:demote', handler('demote')),
	http.post('*/v1/datacenters/:dc\\:repoint', handler('repoint')),
	http.post('*/v1/datacenters/:dc\\:markRecovered', handler('markRecovered')),
	http.post('*/v1/datacenters\\:syncApps', handler('syncApps')),
	http.post('*/v1/datacenters\\:resolveConflict', handler('resolve')),
	http.post('*/v1/datacenters\\:chooseStateRecord', handler('chooseRecord')),
	http.post('*/v1/datacenters/:dc\\:reseedVoter', handler('reseed')),
	http.post('*/v1/arbiter\\:initialize', handler('initArbiter')),
	http.post('*/v1/operations/:operation\\:resume', handler('resume')),
	http.post('*/v1/operations/:operation\\:abandon', handler('abandon')),
];
