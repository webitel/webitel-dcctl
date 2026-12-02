import type {
	WebitelDcctlV1StateRecord as StateRecord,
	WebitelDcctlV1Status as Status,
	WebitelDcctlV1VoterRef as VoterRef,
} from '@/api/gen/_models';

import { resourceId } from './datacenterSummary';

/** Generation, revision and active datacenter: entries that share them are one record, maybe with several payloads. */
export const recordKey = (record: StateRecord): string =>
	[record.generation, record.revision ?? '0', record.active_datacenter].join(
		'|',
	);

/** A voter as a short text: `dc_a`, `arbiter`, or the cluster-wide Consul of stretch. */
export const voterText = (
	voter: Partial<VoterRef>,
	words: { arbiter: string; consul: string },
): string => {
	if (voter.type === 'ARBITER') return words.arbiter;
	return resourceId(voter.datacenter) || words.consul;
};

/** The payloads the operator can keep: every entry of a payload split. */
export const payloadChoices = (
	status: Pick<Status, 'payload_split_records'> | undefined,
): readonly StateRecord[] => status?.payload_split_records ?? [];

/**
 * What keeping `chosen` discards: the other entries of the split with its
 * generation, revision and active datacenter, as the status returned them.
 * `null` when nothing else is held (the entry is not part of a split).
 */
export const discardedBy = (
	status: Pick<Status, 'payload_split_records'> | undefined,
	chosen: StateRecord,
): StateRecord[] | null => {
	const key = recordKey(chosen);
	const rest = payloadChoices(status).filter(
		(entry) => entry !== chosen && recordKey(entry) === key,
	);
	return rest.length ? rest : null;
};

export type ReseedSource =
	| { record: StateRecord }
	| { reason: 'noRecord' | 'severalUncommitted' };

/**
 * The record a reseed copies: the effective record, or without one the only
 * uncommitted record. Otherwise the reason there is nothing to copy.
 */
export const reseedSource = (
	status: Pick<Status, 'effective_record' | 'uncommitted_records'> | undefined,
): ReseedSource => {
	if (status?.effective_record) return { record: status.effective_record };
	const uncommitted = status?.uncommitted_records ?? [];
	if (uncommitted.length === 1) return { record: uncommitted[0] };
	return { reason: uncommitted.length ? 'severalUncommitted' : 'noRecord' };
};

/**
 * The Consul KV voter of a datacenter answers but holds no state record.
 * An unreachable voter is not that.
 */
export const voterHasNoRecord = (
	status: Pick<Status, 'voters'> | undefined,
	datacenterId: string,
): boolean =>
	(status?.voters ?? []).some(
		(voter) =>
			voter.type === 'DATACENTER' &&
			resourceId(voter.datacenter) === datacenterId &&
			voter.reachable === true &&
			!voter.error &&
			!voter.generation,
	);

const stable = (value: unknown): unknown => {
	if (Array.isArray(value)) return value.map(stable);
	if (value && typeof value === 'object') {
		return Object.fromEntries(
			Object.entries(value)
				.filter(([, item]) => item !== undefined && item !== null)
				.sort(([a], [b]) => (a < b ? -1 : 1))
				.map(([key, item]) => [key, stable(item)]),
		);
	}
	return value;
};

/** The payload of a record: every field but `update_time` and `voters`, in a stable text. */
export const payloadText = (record: StateRecord): string => {
	const { update_time: _time, voters: _voters, ...payload } = record;
	return JSON.stringify(stable(payload));
};

/** The same payload, as the server compares: every field but `update_time` and `voters`. */
export const samePayload = (a: StateRecord, b: StateRecord): boolean =>
	payloadText(a) === payloadText(b);

export type PayloadGroupKind = 'effective' | 'conflict' | 'undetermined';

export interface PayloadGroup {
	kind: PayloadGroupKind;
	/** `dc_a`: the active datacenter of the record. */
	datacenter: string;
	entries: readonly StateRecord[];
}

/**
 * The payload entries by record: the effective one, each conflict side, the
 * undetermined ones. A split record is never settled, so `effective_record` is
 * absent while it lasts: the effective one is told by the generation and the
 * active datacenter of the status.
 */
export const payloadGroups = (
	status:
		| Pick<
				Status,
				| 'payload_split_records'
				| 'conflict_records'
				| 'generation'
				| 'active_datacenter'
		  >
		| undefined,
): PayloadGroup[] => {
	const groups = new Map<string, PayloadGroup>();
	const isEffective = (entry: StateRecord): boolean =>
		!!status?.generation &&
		entry.generation === status.generation &&
		entry.active_datacenter === status.active_datacenter;
	for (const entry of payloadChoices(status)) {
		const key = recordKey(entry);
		const found = groups.get(key);
		if (found) {
			(found.entries as StateRecord[]).push(entry);
			continue;
		}
		let kind: PayloadGroupKind = 'undetermined';
		if (isEffective(entry)) kind = 'effective';
		else if (
			(status?.conflict_records ?? []).some((c) => recordKey(c) === key)
		) {
			kind = 'conflict';
		}
		groups.set(key, {
			kind,
			datacenter: resourceId(entry.active_datacenter),
			entries: [entry],
		});
	}
	return [...groups.values()];
};
