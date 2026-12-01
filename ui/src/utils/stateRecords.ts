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
	voter: VoterRef,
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

const sameList = (a: readonly string[] = [], b: readonly string[] = []) =>
	a.length === b.length && a.every((item, index) => item === b[index]);

/** The same payload: every field but `update_time` and `voters`, as the server compares. */
export const samePayload = (a: StateRecord, b: StateRecord): boolean =>
	recordKey(a) === recordKey(b) &&
	!!a.forced === !!b.forced &&
	(a.operation ?? '') === (b.operation ?? '') &&
	(a.patroni_timeline ?? '') === (b.patroni_timeline ?? '') &&
	sameList(a.needs_recovery_datacenters, b.needs_recovery_datacenters);
