import { describe, expect, it } from 'vitest';

import type { WebitelDcctlV1Check as Check } from '@/api/gen/_models';

import {
	blockingChecks,
	buildConfirmation,
	discardBytes,
	groupChecks,
	lostVoters,
	needSignature,
	previewOfOperation,
	previewOfPreflight,
	requiredConfirmations,
} from './actionPreview';

const isolation: Check = {
	id: 'coord.isolation',
	result: 'FAIL',
	effect: 'CONFIRM',
	confirmation: 'isolation',
};
const divergence = (facts: Check['facts']): Check => ({
	id: 'patroni.divergence',
	result: 'FAIL',
	effect: 'CONFIRM',
	confirmation: 'max_discard_bytes',
	facts,
});

const lost = (...voters: NonNullable<Check['lost_voters']>): Check => ({
	id: 'op.generation_determined',
	result: 'FAIL',
	effect: 'CONFIRM',
	confirmation: 'lost_voters',
	lost_voters: voters,
});
const dcB = { type: 'DATACENTER', datacenter: 'datacenters/dc_b' } as const;
const arbiter = { type: 'ARBITER' } as const;

const unread = (...copies: string[]): Check => ({
	id: 'op.copies_read',
	result: 'FAIL',
	effect: 'CONFIRM',
	confirmation: 'unread_operation_copies',
	unread_operation_copies: copies,
});

describe('unread operation copies', () => {
	it('derives the need from the check, with its datacenters once', () => {
		const [need] = requiredConfirmations([
			unread('datacenters/dc_a', 'datacenters/dc_a', 'datacenters/dc_b'),
		]);
		expect(need.field).toBe('unread_operation_copies');
		expect(need.copies).toEqual(['datacenters/dc_a', 'datacenters/dc_b']);
	});

	it('collapses checks with the same set, in any order, into one need', () => {
		const needs = requiredConfirmations([
			unread('datacenters/dc_a', 'datacenters/dc_b'),
			unread('datacenters/dc_b', 'datacenters/dc_a'),
		]);
		expect(needs).toHaveLength(1);
		expect(needs[0].checks).toHaveLength(2);
	});

	it('blocks on different or empty sets', () => {
		const different = [unread('datacenters/dc_a'), unread('datacenters/dc_b')];
		expect(requiredConfirmations(different)).toEqual([]);
		expect(blockingChecks(different)).toEqual(different);
		const empty = unread();
		expect(requiredConfirmations([empty])).toEqual([]);
		expect(blockingChecks([empty])).toEqual([empty]);
		expect(blockingChecks([unread('datacenters/dc_a')])).toEqual([]);
	});

	it('sends exactly the set of the check, next to lost voters', () => {
		const needs = requiredConfirmations([
			lost(arbiter),
			unread('datacenters/dc_c'),
		]);
		expect(
			buildConfirmation(
				needs,
				new Set(['lost_voters', 'unread_operation_copies']),
			),
		).toEqual({
			lost_voters: [arbiter],
			unread_operation_copies: ['datacenters/dc_c'],
		});
		expect(buildConfirmation(needs, new Set())).toBeUndefined();
	});

	it('changes the signature when the set changes, not when its order does', () => {
		const sign = (check: Check) =>
			needSignature(requiredConfirmations([check])[0]);
		expect(sign(unread('datacenters/dc_a', 'datacenters/dc_b'))).toBe(
			sign(unread('datacenters/dc_b', 'datacenters/dc_a')),
		);
		expect(sign(unread('datacenters/dc_a'))).not.toBe(
			sign(unread('datacenters/dc_a', 'datacenters/dc_b')),
		);
	});
});

describe('groupChecks', () => {
	it('puts failures first, then warnings, then the rest', () => {
		const checks: Check[] = [
			{ id: 'a', result: 'PASS' },
			{ id: 'b', result: 'FAIL' },
			{ id: 'c', result: 'WARN' },
			{ id: 'd', result: 'SKIP' },
		];
		const groups = groupChecks(checks);
		expect(groups.fail.map((c) => c.id)).toEqual(['b']);
		expect(groups.warn.map((c) => c.id)).toEqual(['c']);
		expect(groups.rest.map((c) => c.id)).toEqual(['a', 'd']);
	});
});

describe('discardBytes', () => {
	it.each([
		[{ divergence_bytes: 4096 }, '4096'],
		[{ lag_bytes: 12 }, '12'],
		[{ divergence_bytes: '77' }, '77'],
		[{ divergence_bytes: 0 }, '0'],
		[{ known: false }, null],
		[{ divergence_bytes: -1 }, null],
		[undefined, null],
	] as const)('%j -> %s', (facts, expected) => {
		expect(discardBytes(divergence(facts as Check['facts']))).toBe(expected);
	});
});

describe('requiredConfirmations', () => {
	it('groups failed confirm checks by field', () => {
		const needs = requiredConfirmations([
			isolation,
			divergence({ divergence_bytes: 100 }),
			{ ...isolation, id: 'other.isolation' },
			{ ...isolation, result: 'PASS', id: 'passed' },
			{ id: 'block', result: 'FAIL', effect: 'BLOCK' },
		]);
		expect(needs.map((n) => n.field)).toEqual([
			'isolation',
			'max_discard_bytes',
		]);
		expect(needs[0].checks).toHaveLength(2);
		expect(needs[1].bytes).toBe('100');
	});

	it('takes the largest amount when several checks share the bound', () => {
		const [need] = requiredConfirmations([
			divergence({ divergence_bytes: 100 }),
			divergence({ lag_bytes: 5000 }),
		]);
		expect(need.bytes).toBe('5000');
	});

	it('leaves out an amount that is not known: no bound covers it', () => {
		expect(requiredConfirmations([divergence({ known: false })])).toEqual([]);
	});
});

describe('lost voters', () => {
	it('derives the need from the check, with its voters', () => {
		const [need] = requiredConfirmations([lost(dcB, arbiter)]);
		expect(need.field).toBe('lost_voters');
		expect(need.voters).toEqual([dcB, arbiter]);
	});

	it('lists each voter once', () => {
		expect(
			lostVoters(lost(dcB, { ...dcB }, arbiter, { type: 'DATACENTER' })),
		).toEqual([dcB, arbiter, { type: 'DATACENTER' }]);
	});

	it('collapses checks with the same set, in any order, into one need', () => {
		const [need] = requiredConfirmations([
			lost(dcB, arbiter),
			lost(arbiter, dcB),
		]);
		expect(need.checks).toHaveLength(2);
		expect(need.voters).toEqual([dcB, arbiter]);
	});

	it('cannot be confirmed when the checks carry different sets: they block', () => {
		const checks = [lost(dcB, arbiter), lost(dcB)];
		expect(requiredConfirmations(checks)).toEqual([]);
		expect(blockingChecks(checks)).toEqual(checks);
	});

	it('cannot be confirmed without voters: the check blocks', () => {
		const empty = lost();
		expect(requiredConfirmations([empty])).toEqual([]);
		expect(blockingChecks([empty])).toEqual([empty]);
		expect(blockingChecks([lost(dcB)])).toEqual([]);
	});

	it('sends exactly the set of the check', () => {
		const needs = requiredConfirmations([
			lost(arbiter, { type: 'DATACENTER' }),
		]);
		expect(buildConfirmation(needs, new Set(['lost_voters']))).toEqual({
			lost_voters: [arbiter, { type: 'DATACENTER' }],
		});
		expect(buildConfirmation(needs, new Set())).toBeUndefined();
	});

	it('changes the signature when the set changes, not when its order does', () => {
		const sign = (check: Check) =>
			needSignature(requiredConfirmations([check])[0]);
		expect(sign(lost(dcB, arbiter))).toBe(sign(lost(arbiter, dcB)));
		expect(sign(lost(dcB))).not.toBe(sign(lost(dcB, arbiter)));
		expect(sign(lost(dcB))).not.toBe(
			sign(lost({ type: 'DATACENTER', datacenter: 'datacenters/dc_c' })),
		);
	});
});

describe('blockingChecks', () => {
	it('lists blocking failures and unknown discard amounts', () => {
		const block: Check = { id: 'b', result: 'FAIL', effect: 'BLOCK' };
		const unknown = divergence({ known: false });
		const known = divergence({ divergence_bytes: 1 });
		expect(blockingChecks([block, unknown, known, isolation])).toEqual([
			block,
			unknown,
		]);
	});
});

describe('buildConfirmation', () => {
	const needs = requiredConfirmations([
		isolation,
		divergence({ divergence_bytes: 4096 }),
	]);

	it('sends only what is accepted, the bound as the shown amount', () => {
		expect(
			buildConfirmation(needs, new Set(['isolation', 'max_discard_bytes'])),
		).toEqual({ isolation: true, max_discard_bytes: '4096' });
		expect(buildConfirmation(needs, new Set(['isolation']))).toEqual({
			isolation: true,
		});
	});

	it('is absent when nothing is accepted', () => {
		expect(buildConfirmation(needs, new Set())).toBeUndefined();
	});
});

describe('previews', () => {
	it('reads an operation of a dry run', () => {
		expect(
			previewOfOperation({
				checks: [{ id: 'a' }],
				steps: [{ type: 'VERIFY' }],
				mode: 'QUORUM',
			}),
		).toEqual({
			checks: [{ id: 'a' }],
			steps: [{ type: 'VERIFY' }],
			mode: 'QUORUM',
		});
	});

	it('is empty for an operation without checks and steps', () => {
		expect(previewOfOperation({})).toEqual({
			checks: [],
			steps: [],
			mode: undefined,
		});
	});

	it('has no preview without preflight', () => {
		expect(previewOfPreflight(undefined)).toBeNull();
		expect(previewOfPreflight({ mode: 'FORCED' })?.mode).toBe('FORCED');
	});
});
