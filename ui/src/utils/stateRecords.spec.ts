import { describe, expect, it } from 'vitest';

import type { WebitelDcctlV1StateRecord as StateRecord } from '@/api/gen/_models';

import { needSignature } from './actionPreview';
import {
	discardedBy,
	payloadGroups,
	recordKey,
	reseedSource,
	samePayload,
	voterHasNoRecord,
	voterText,
} from './stateRecords';

const record = (extra: Partial<StateRecord> = {}): StateRecord => ({
	generation: '7',
	revision: '1',
	active_datacenter: 'datacenters/dc_a',
	...extra,
});

describe('discardedBy', () => {
	const x = record({ patroni_timeline: '5' });
	const y = record({ patroni_timeline: '6' });
	const z = record({ patroni_timeline: '7' });
	const other = record({ generation: '8', patroni_timeline: '1' });
	const otherSide = record({
		active_datacenter: 'datacenters/dc_b',
		patroni_timeline: '2',
	});

	it('takes the other payloads of the same generation, revision and datacenter, untouched', () => {
		const status = { payload_split_records: [x, other, y, otherSide, z] };

		const discarded = discardedBy(status, x);

		expect(discarded).toEqual([y, z]);
		expect(discarded?.[0]).toBe(y);
	});

	it('treats a missing revision as 0', () => {
		const a = record({ revision: undefined, patroni_timeline: '1' });
		const b = record({ revision: '0', patroni_timeline: '2' });

		expect(discardedBy({ payload_split_records: [a, b] }, a)).toEqual([b]);
	});

	it('is null when nothing else is held', () => {
		expect(discardedBy({ payload_split_records: [x, other] }, x)).toBeNull();
		expect(discardedBy({}, x)).toBeNull();
	});
});

describe('reseedSource', () => {
	it('prefers the effective record', () => {
		const effective = record();
		expect(
			reseedSource({
				effective_record: effective,
				uncommitted_records: [record({ generation: '8' })],
			}),
		).toEqual({ record: effective });
	});

	it('takes the only uncommitted record without an effective one', () => {
		const only = record({ generation: '8' });
		expect(reseedSource({ uncommitted_records: [only] })).toEqual({
			record: only,
		});
	});

	it('says why there is nothing to copy', () => {
		expect(reseedSource({})).toEqual({ reason: 'noRecord' });
		expect(reseedSource({ uncommitted_records: [record(), record()] })).toEqual(
			{ reason: 'severalUncommitted' },
		);
	});
});

describe('voterHasNoRecord', () => {
	const voters = [
		{
			type: 'DATACENTER' as const,
			datacenter: 'datacenters/dc_b',
			reachable: true,
		},
	];

	it('is true for an answering voter without a generation', () => {
		expect(voterHasNoRecord({ voters }, 'dc_b')).toBe(true);
	});

	it.each([
		['another datacenter', 'dc_a', voters],
		[
			'an unreachable voter',
			'dc_b',
			[{ ...voters[0], reachable: false, error: 'TIMEOUT' as const }],
		],
		['a voter with a record', 'dc_b', [{ ...voters[0], generation: '7' }]],
		['the arbiter', 'dc_b', [{ type: 'ARBITER' as const, reachable: true }]],
	])('is false for %s', (_name, id, list) => {
		expect(voterHasNoRecord({ voters: list }, id)).toBe(false);
	});
});

describe('samePayload and recordKey', () => {
	it('ignores update time and voters, and nothing else', () => {
		const a = record({ update_time: '2026-12-01T10:00:00Z', voters: [] });
		const b = record({ update_time: '2026-12-01T11:00:00Z' });

		expect(samePayload(a, b)).toBe(true);
		expect(samePayload(a, record({ patroni_timeline: '9' }))).toBe(false);
		expect(samePayload(a, record({ forced: true }))).toBe(false);
		expect(recordKey(a)).toBe('7|1|datacenters/dc_a');
	});

	it('compares a field it does not know about', () => {
		const future = { ...record(), next_field: 'x' } as StateRecord;

		expect(samePayload(record(), future)).toBe(false);
		expect(samePayload(future, { ...future })).toBe(true);
	});

	it('does not let voters or time change what the operator accepted', () => {
		const need = (voters: StateRecord['voters'], time: string) =>
			needSignature({
				field: 'discarded_records',
				checks: [],
				records: [record({ voters, update_time: time })],
			});

		expect(need([], '2026-12-01T10:00:00Z')).toBe(
			need([{ type: 'ARBITER' }], '2026-12-01T11:00:00Z'),
		);
	});
});

describe('voterText', () => {
	const words = { arbiter: 'arbiter', consul: 'cluster Consul' };

	it('names a datacenter, the arbiter and the stretch Consul', () => {
		expect(
			voterText({ type: 'DATACENTER', datacenter: 'datacenters/dc_a' }, words),
		).toBe('dc_a');
		expect(voterText({ type: 'ARBITER' }, words)).toBe('arbiter');
		expect(voterText({ type: 'DATACENTER' }, words)).toBe('cluster Consul');
	});
});

describe('payloadGroups', () => {
	const sideB = record({
		active_datacenter: 'datacenters/dc_b',
		revision: '0',
	});
	const status = {
		generation: '7',
		active_datacenter: 'datacenters/dc_a',
		conflict_records: [sideB],
		payload_split_records: [
			record({ patroni_timeline: '5' }),
			record({ patroni_timeline: '6' }),
			{ ...sideB, patroni_timeline: '1' },
			record({ generation: '9', patroni_timeline: '2' }),
		],
	};

	it('tells the effective record by the generation and datacenter of the status, as its split has no effective_record', () => {
		expect(payloadGroups(status).map((g) => g.kind)).toEqual([
			'effective',
			'conflict',
			'undetermined',
		]);
	});

	it('groups the payloads of one record', () => {
		expect(payloadGroups(status).map((g) => g.entries.length)).toEqual([
			2, 1, 1,
		]);
	});

	it('has no effective record without a generation', () => {
		const kinds = payloadGroups({ ...status, generation: undefined }).map(
			(g) => g.kind,
		);

		expect(kinds).not.toContain('effective');
	});
});
