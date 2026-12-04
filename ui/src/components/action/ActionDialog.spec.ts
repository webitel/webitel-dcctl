import { flushPromises } from '@vue/test-utils';
import { HttpResponse, http } from 'msw';
import {
	afterAll,
	afterEach,
	beforeAll,
	beforeEach,
	describe,
	expect,
	it,
} from 'vitest';

import type {
	WebitelDcctlV1Operation as Operation,
	WebitelDcctlV1StateRecord as StateRecord,
} from '@/api/gen/_models';
import { type ActionVariant, setActionVariant } from '@/mocks/actionVariants';
import { MOCK_USER } from '@/mocks/handlers';
import { MOCK_OPERATION_IDS } from '@/mocks/operationVariants';
import { server } from '@/mocks/server';
import { buildStatus, setStatusVariant } from '@/mocks/statusVariants';
import { useAuthStore } from '@/stores/auth';
import { useStatusStore } from '@/stores/status';
import { mountWithApp } from '@/tests/mountWithApp';
import { waitForLazy } from '@/tests/waitForLazy';
import type { ActionKind } from '@/utils/actionAvailability';
import { encodeBasicToken } from '@/utils/basicAuth';
import ActionDialog from './ActionDialog.vue';

const TOKEN = encodeBasicToken(MOCK_USER.name, MOCK_USER.password);

interface Posted {
	url: string;
	body: Record<string, unknown>;
}

let posted: Posted[] = [];

beforeAll(() => {
	server.listen({ onUnhandledFrame: 'error' });
	server.events.on('request:start', ({ request }) => {
		if (request.method !== 'POST') return;
		const copy = request.clone();
		void copy.json().then((body) => {
			posted.push({ url: new URL(request.url).pathname, body });
		});
	});
});
beforeEach(() => {
	posted = [];
});
afterEach(() => {
	server.resetHandlers();
	setActionVariant('ok');
	setStatusVariant('normal');
});
afterAll(() => server.close());

type Props = {
	kind: ActionKind;
	datacenter?: string;
	operation?: Operation;
	candidates?: { id: string; role?: string }[];
};

const open = async (variant: ActionVariant, props: Props) => {
	setActionVariant(variant);
	const mounted = await mountWithApp(ActionDialog, props, TOKEN);
	return mounted;
};

type Mounted = Awaited<ReturnType<typeof open>>;

const find = (mounted: Mounted, test: string) =>
	mounted.wrapper.find(`[data-test="${test}"]`);

const until = (mounted: Mounted, test: string) =>
	waitForLazy(() => expect(find(mounted, test).exists()).toBe(true));

const runButton = (mounted: Mounted) => find(mounted, 'action-run');

const runDisabled = (mounted: Mounted) =>
	runButton(mounted).attributes('disabled') !== undefined;

const typeName = async (mounted: Mounted, name: string) => {
	const input = mounted.wrapper.find('[data-test="action-typed"] input');
	await input.setValue(name);
};

const accept = async (mounted: Mounted, field: string) => {
	await mounted.wrapper
		.find(`[data-test="confirm-${field}"] input`)
		.setValue(true);
};

const run = async (mounted: Mounted) => {
	await runButton(mounted).trigger('click');
	await flushPromises();
};

/** The etag the mocked server gives the operation, and the one it has after another writer. */
const ETAG_1 = 'etag-switch-interrupted';
const ETAG_2 = 'etag-switch-interrupted-2';

const interrupted: Operation = {
	name: 'operations/switch-interrupted',
	type: 'SWITCH',
	state: 'INTERRUPTED',
	etag: ETAG_1,
	revision: '5',
	target: 'datacenters/dc_b',
	steps: [{ type: 'GENERATION', state: 'PENDING', point_of_no_return: true }],
};

describe('dry run', () => {
	it('shows the plan and the checks and calls with validate_only first', async () => {
		const mounted = await open('ok', { kind: 'switch', datacenter: 'dc_b' });
		await until(mounted, 'action-outcome-ok');

		expect(
			mounted.wrapper.findAll('[data-test="action-plan-step"]'),
		).toHaveLength(6);
		expect(find(mounted, 'action-plan').text()).toContain('point of no return');
		// A warning is shown, passed checks are folded away.
		expect(find(mounted, 'check-coord.quorum').exists()).toBe(true);
		const rest = find(mounted, 'checks-rest');
		expect(rest.find('[data-test="check-coord.lock_free"]').exists()).toBe(
			true,
		);
		expect(rest.find('[data-test="check-coord.quorum"]').exists()).toBe(false);
		expect(find(mounted, 'action-confirmations').exists()).toBe(false);
		expect(posted).toHaveLength(1);
		expect(posted[0].url).toBe('/dcctl/api/v1/datacenters/dc_b:switch');
		expect(posted[0].body).toMatchObject({ validate_only: true });
		expect(posted[0].body).not.toHaveProperty('confirmation');
	});

	it('waits for the dry run before offering the action', async () => {
		const mounted = await open('ok', {
			kind: 'markRecovered',
			datacenter: 'dc_b',
		});
		expect(find(mounted, 'action-checking').exists()).toBe(true);
		expect(runDisabled(mounted)).toBe(true);
		await until(mounted, 'action-outcome-ok');
		expect(runDisabled(mounted)).toBe(false);
	});
});

describe('typed name guard', () => {
	it('keeps the action off until the exact datacenter name is typed', async () => {
		const mounted = await open('ok', { kind: 'switch', datacenter: 'dc_b' });
		await until(mounted, 'action-outcome-ok');

		expect(find(mounted, 'action-typed').text()).toContain(
			'Type dc_b to confirm',
		);
		expect(runDisabled(mounted)).toBe(true);

		await typeName(mounted, 'dc_a');
		expect(runDisabled(mounted)).toBe(true);
		expect(find(mounted, 'action-typed-mismatch').exists()).toBe(true);

		await typeName(mounted, 'dc_b');
		expect(runDisabled(mounted)).toBe(false);
		expect(find(mounted, 'action-typed-mismatch').exists()).toBe(false);
	});

	it.each([
		['switch', true],
		['failover', true],
		['demote', true],
		['markRecovered', false],
		['syncApps', false],
		['abandon', false],
	] as const)('%s asks for the name: %s', async (kind, asked) => {
		const mounted = await open('ok', {
			kind,
			datacenter: 'dc_b',
			operation: kind === 'abandon' ? interrupted : undefined,
		});
		await until(mounted, 'action-outcome-ok');
		expect(find(mounted, 'action-typed').exists()).toBe(asked);
	});

	it('asks for the name on repoint only when the dry run needs a discard bound', async () => {
		const quiet = await open('ok', { kind: 'repoint', datacenter: 'dc_b' });
		await until(quiet, 'action-outcome-ok');
		expect(find(quiet, 'action-typed').exists()).toBe(false);

		const discarding = await open('confirmation', {
			kind: 'repoint',
			datacenter: 'dc_b',
		});
		await until(discarding, 'action-outcome-confirm');
		expect(find(discarding, 'action-typed').exists()).toBe(true);
	});
});

describe('success', () => {
	it('runs the real call with the same request id and opens the operation', async () => {
		const mounted = await open('ok', { kind: 'switch', datacenter: 'dc_b' });
		await until(mounted, 'action-outcome-ok');
		await typeName(mounted, 'dc_b');

		await run(mounted);

		await waitForLazy(() =>
			expect(mounted.router.currentRoute.value.name).toBe('operation'),
		);
		expect(mounted.router.currentRoute.value.params.id).toBe(
			MOCK_OPERATION_IDS.progress,
		);
		expect(posted).toHaveLength(2);
		expect(posted[1].body).toMatchObject({ validate_only: false });
		expect(posted[1].body.request_id).toMatch(/^[0-9a-f-]{36}$/);
		expect(posted[1].body.request_id).toBe(posted[0].body.request_id);
		expect(mounted.wrapper.emitted('done')).toHaveLength(1);
		expect(mounted.wrapper.emitted('close')).toHaveLength(1);
	});
});

describe('confirmations', () => {
	it('collects the required confirmations and sends them with the amount shown', async () => {
		const mounted = await open('confirmation', {
			kind: 'failover',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-outcome-confirm');

		expect(find(mounted, 'confirm-isolation').exists()).toBe(true);
		expect(find(mounted, 'confirm-max_discard_bytes').text()).toContain('1 kB');
		expect(find(mounted, 'action-mode').text()).toBe('Forced');
		// The plan comes from the preflight of the refusal.
		expect(
			mounted.wrapper.findAll('[data-test="action-plan-step"]'),
		).toHaveLength(6);

		await typeName(mounted, 'dc_b');
		expect(runDisabled(mounted)).toBe(true);
		await accept(mounted, 'isolation');
		expect(runDisabled(mounted)).toBe(true);
		await accept(mounted, 'max_discard_bytes');
		expect(runDisabled(mounted)).toBe(false);

		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.router.currentRoute.value.name).toBe('operation'),
		);
		expect(posted[1].body).toMatchObject({
			validate_only: false,
			confirmation: { isolation: true, max_discard_bytes: '1024' },
		});
	});

	it('shows the missing confirmations again when the real call finds more', async () => {
		const mounted = await open('confirmation-grew', {
			kind: 'failover',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-outcome-confirm');
		await typeName(mounted, 'dc_b');
		await accept(mounted, 'isolation');
		await accept(mounted, 'max_discard_bytes');

		await run(mounted);

		await until(mounted, 'action-facts-changed');
		expect(mounted.router.currentRoute.value.name).not.toBe('operation');
		expect(find(mounted, 'confirm-max_discard_bytes').text()).toContain('2 kB');
		// The isolation is the same fact and stays given; the amount grew and must be given again.
		expect(
			find(mounted, 'confirm-isolation').find('input').element.checked,
		).toBe(true);
		expect(
			find(mounted, 'confirm-max_discard_bytes').find('input').element.checked,
		).toBe(false);
		expect(runDisabled(mounted)).toBe(true);

		await accept(mounted, 'max_discard_bytes');
		expect(runDisabled(mounted)).toBe(false);
		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.router.currentRoute.value.name).toBe('operation'),
		);
		expect(posted.at(-1)?.body).toMatchObject({
			confirmation: { isolation: true, max_discard_bytes: '2048' },
		});
	});
});

describe('refusals', () => {
	it('shows the failing check and the violations, and no way to confirm, on a failed preflight', async () => {
		const mounted = await open('preflight-failed', {
			kind: 'failover',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-outcome-blocked');

		expect(find(mounted, 'check-patroni.target_lag').text()).toContain(
			'dc_b lags 52428800 bytes',
		);
		expect(find(mounted, 'violation-check').text()).toContain(
			'patroni.target_lag',
		);
		// A confirmation violation is information: nothing to tick, and the action stays off.
		expect(find(mounted, 'violation-confirmation').exists()).toBe(true);
		expect(find(mounted, 'action-confirmations').exists()).toBe(false);
		expect(mounted.wrapper.find('[data-test^="confirm-"]').exists()).toBe(
			false,
		);
		expect(find(mounted, 'action-pending').exists()).toBe(true);
		await typeName(mounted, 'dc_b');
		expect(runDisabled(mounted)).toBe(true);
		expect(find(mounted, 'action-check-again').exists()).toBe(true);
		expect(posted).toHaveLength(1);
	});

	it('keeps the dialog open with a clear message when the lock is busy', async () => {
		const mounted = await open('lock-busy', {
			kind: 'switch',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-outcome-ok');
		await typeName(mounted, 'dc_b');

		await run(mounted);

		await until(mounted, 'action-refusal');
		expect(find(mounted, 'action-refusal').text()).toContain(
			'Another instance holds the lock of the operations.',
		);
		expect(find(mounted, 'refusal-metadata').text()).toContain(
			'Held by: dcctl-b1',
		);
		expect(find(mounted, 'refusal-metadata').text()).toContain(
			'Datacenter: dc_b',
		);
		expect(find(mounted, 'action-refusal').text()).toContain('dcctl.lock.busy');
		expect(mounted.router.currentRoute.value.name).not.toBe('operation');
		expect(mounted.wrapper.emitted('close')).toBeUndefined();
		// The preflight of the refusal shows the failing lock check: check again before trying again.
		expect(find(mounted, 'check-coord.lock_free').exists()).toBe(true);
		expect(runDisabled(mounted)).toBe(true);
		expect(find(mounted, 'action-check-again').exists()).toBe(true);
	});

	it('links to the running operation', async () => {
		const mounted = await open('operation-running', {
			kind: 'switch',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-refusal');

		expect(find(mounted, 'action-refusal').text()).toContain(
			'Another operation is running or interrupted.',
		);
		expect(find(mounted, 'refusal-operation').attributes('href')).toContain(
			`/operations/${MOCK_OPERATION_IDS.progress}`,
		);
		expect(runDisabled(mounted)).toBe(true);
		expect(find(mounted, 'action-check-again').exists()).toBe(true);
	});

	it('words a 503 and keeps the server detail out of the way', async () => {
		const mounted = await open('unavailable', {
			kind: 'switch',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-refusal');

		expect(find(mounted, 'action-refusal').text()).toContain(
			'The instance that leads this action does not answer.',
		);
		expect(find(mounted, 'action-refusal').text()).toContain(
			'Instance: dcctl-b1',
		);
		expect(runDisabled(mounted)).toBe(true);
	});

	it('lists the violations of an invalid request through the shared formatter', async () => {
		const mounted = await open('invalid', {
			kind: 'switch',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-refusal');

		expect(find(mounted, 'violation-field').text()).toBe(
			'request_id: must be a UUID',
		);
	});

	it('checks again after a refusal', async () => {
		const mounted = await open('operation-running', {
			kind: 'switch',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-refusal');

		setActionVariant('ok');
		await find(mounted, 'action-check-again').trigger('click');

		await until(mounted, 'action-outcome-ok');
		expect(find(mounted, 'action-refusal').exists()).toBe(false);
		expect(posted).toHaveLength(2);
	});
});

describe('resolve', () => {
	it('asks for the winner first, then runs the dry run for it', async () => {
		const mounted = await open('ok', {
			kind: 'resolve',
			candidates: [
				{ id: 'dc_a', role: 'PRIMARY' },
				{ id: 'dc_b', role: 'STANDBY_LEADER' },
			],
		});
		await until(mounted, 'action-winner');
		expect(posted).toHaveLength(0);
		expect(find(mounted, 'action-winner').text()).toContain('Patroni: primary');
		expect(runDisabled(mounted)).toBe(true);

		await find(mounted, 'winner-dc_b').setValue(true);
		await until(mounted, 'action-outcome-ok');
		expect(posted[0].url).toBe('/dcctl/api/v1/datacenters:resolveConflict');
		expect(posted[0].body).toMatchObject({
			winner: 'datacenters/dc_b',
			validate_only: true,
		});

		expect(find(mounted, 'action-typed').text()).toContain(
			'Type dc_b to confirm',
		);
		await typeName(mounted, 'dc_b');
		expect(runDisabled(mounted)).toBe(false);
	});
});

describe('resume and abandon', () => {
	it('resume in forced mode needs the isolation and the target name', async () => {
		const mounted = await open('confirmation', {
			kind: 'resume',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-confirm');

		expect(find(mounted, 'action-resume-forced').exists()).toBe(true);
		expect(find(mounted, 'action-typed').text()).toContain(
			'Type dc_b to confirm',
		);
		await typeName(mounted, 'dc_b');
		await accept(mounted, 'isolation');
		expect(runDisabled(mounted)).toBe(false);

		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.wrapper.emitted('done')).toHaveLength(1),
		);
		expect(posted[1].url).toBe(
			'/dcctl/api/v1/operations/switch-interrupted:resume',
		);
		expect(posted[1].body).toMatchObject({
			confirmation: { isolation: true },
		});
		expect(posted[1].body).not.toHaveProperty('request_id');
		expect(mounted.router.currentRoute.value.params.id).toBe(
			'switch-interrupted',
		);
	});

	it('abandon warns when the point of no return was passed', async () => {
		const passed: Operation = {
			...interrupted,
			steps: [
				{ type: 'GENERATION', state: 'SUCCEEDED', point_of_no_return: true },
			],
		};
		const mounted = await open('ok', { kind: 'abandon', operation: passed });
		await until(mounted, 'action-outcome-ok');
		expect(find(mounted, 'action-abandon-warning').text()).toContain(
			'The point of no return is passed',
		);

		const ahead = await open('ok', { kind: 'abandon', operation: interrupted });
		await until(ahead, 'action-outcome-ok');
		expect(find(ahead, 'action-abandon-warning').text()).toContain(
			'is not passed',
		);
	});
});

describe('etag of the shown operation', () => {
	const bodiesOf = () => posted.map((item) => item.body);
	const dryRuns = () =>
		posted.filter((item) => item.body.validate_only === true);
	const checked = (mounted: Mounted, field: string) =>
		(
			mounted.wrapper.find(`[data-test="confirm-${field}"] input`)
				.element as HTMLInputElement
		).checked;
	const typedValue = (mounted: Mounted) =>
		(
			mounted.wrapper.find('[data-test="action-typed"] input')
				.element as HTMLInputElement
		).value;
	const mismatchText =
		'The operation changed while you were looking at it. Reload the page.';
	const gate = () => {
		let release: () => void = () => {};
		const opened = new Promise<void>((resolve) => {
			release = resolve;
		});
		return { opened, release };
	};
	const answerOk = () => HttpResponse.json({ checks: [], steps: [] });
	const abandonWith = (
		answer: (
			body: { validate_only?: boolean; etag?: string },
			n: number,
		) => Response | Promise<Response>,
	) => {
		let n = 0;
		server.use(
			http.post('*/v1/operations/:operation\\:abandon', async ({ request }) => {
				n += 1;
				return answer(
					(await request.clone().json()) as {
						validate_only?: boolean;
						etag?: string;
					},
					n,
				);
			}),
		);
	};
	const mismatchBody = (etag: string, revision: string) =>
		HttpResponse.json(
			{
				code: 409,
				id: 'dcctl.etag.mismatch',
				detail: 'changed',
				operation: { ...interrupted, etag, revision },
			},
			{ status: 409 },
		);

	it('sends it in the dry run and in the real call', async () => {
		const mounted = await open('ok', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-ok');
		await run(mounted);

		expect(bodiesOf()).toMatchObject([
			{ validate_only: true, etag: ETAG_1 },
			{ validate_only: false, etag: ETAG_1 },
		]);
	});

	it('starts over when the shown operation changes: new etag, new tick, name cleared', async () => {
		const mounted = await open('confirmation', {
			kind: 'resume',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-confirm');
		await typeName(mounted, 'dc_b');
		await accept(mounted, 'isolation');
		expect(typedValue(mounted)).toBe('dc_b');
		expect(runDisabled(mounted)).toBe(false);

		await mounted.wrapper.setProps({
			operation: { ...interrupted, etag: 'etag-9', revision: '6' },
		});
		await waitForLazy(() => expect(posted).toHaveLength(2));

		expect(bodiesOf()[1]).toMatchObject({
			validate_only: true,
			etag: 'etag-9',
		});
		await until(mounted, 'action-operation-changed');
		await until(mounted, 'action-outcome-confirm');
		expect(checked(mounted, 'isolation')).toBe(false);
		expect(typedValue(mounted)).toBe('');
		expect(runDisabled(mounted)).toBe(true);

		await typeName(mounted, 'dc_b');
		await accept(mounted, 'isolation');
		await run(mounted);
		expect(bodiesOf()[2]).toMatchObject({
			validate_only: false,
			etag: 'etag-9',
		});
	});

	it('does nothing when the same etag comes again', async () => {
		const mounted = await open('ok', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-ok');

		await mounted.wrapper.setProps({ operation: { ...interrupted } });
		await flushPromises();

		expect(posted).toHaveLength(1);
		expect(find(mounted, 'action-operation-changed').exists()).toBe(false);
	});

	it('does not go back to an older version', async () => {
		const mounted = await open('ok', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-ok');

		await mounted.wrapper.setProps({
			operation: { ...interrupted, etag: 'etag-old', revision: '4' },
		});
		await flushPromises();

		expect(posted).toHaveLength(1);
		expect(find(mounted, 'action-operation-changed').exists()).toBe(false);
		await run(mounted);
		expect(bodiesOf()[1]).toMatchObject({ etag: ETAG_1 });
	});

	it('ignores a dry run that resolves after the operation changed', async () => {
		const first = gate();
		abandonWith(async (_body, n) => {
			if (n === 1) {
				await first.opened;
				return HttpResponse.json({
					checks: [
						{
							id: 'stale.check',
							result: 'FAIL',
							effect: 'BLOCK',
							detail: 'from the old version',
						},
					],
					steps: [],
				});
			}
			return answerOk();
		});
		const mounted = await open('ok', {
			kind: 'abandon',
			operation: interrupted,
		});
		await waitForLazy(() => expect(posted).toHaveLength(1));

		await mounted.wrapper.setProps({
			operation: { ...interrupted, etag: 'etag-9', revision: '6' },
		});
		await until(mounted, 'action-outcome-ok');
		first.release();
		await flushPromises();

		expect(find(mounted, 'check-stale.check').exists()).toBe(false);
		expect(find(mounted, 'action-outcome-ok').exists()).toBe(true);
		expect(bodiesOf()[1]).toMatchObject({ etag: 'etag-9' });
	});

	it('words a 409, takes the operation of the error, asks again and does not resend', async () => {
		const mounted = await open('etag-mismatch', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'isolation');
		await run(mounted);

		await until(mounted, 'action-operation-changed');
		await waitForLazy(() => expect(posted).toHaveLength(3));
		expect(find(mounted, 'action-operation-changed').text()).toBe(
			'The operation changed after the dialog opened. It was checked again; confirm again.',
		);
		// Dry run, the real call that was refused, the dry run of the new version: no second real call.
		expect(bodiesOf()).toMatchObject([
			{ validate_only: true, etag: ETAG_1 },
			{ validate_only: false, etag: ETAG_1 },
			{ validate_only: true, etag: ETAG_2 },
		]);
		await until(mounted, 'action-outcome-confirm');
		expect(checked(mounted, 'isolation')).toBe(false);
		expect(runDisabled(mounted)).toBe(true);
		expect(mounted.wrapper.emitted('done')).toBeUndefined();

		await accept(mounted, 'isolation');
		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.wrapper.emitted('done')).toHaveLength(1),
		);
		expect(bodiesOf()[3]).toMatchObject({
			validate_only: false,
			etag: ETAG_2,
		});
	});

	it('follows a 409 of the dry run itself', async () => {
		const mounted = await open('etag-mismatch-stale', {
			kind: 'abandon',
			operation: interrupted,
		});

		await waitForLazy(() => expect(posted).toHaveLength(2));
		await until(mounted, 'action-operation-changed');
		await until(mounted, 'action-outcome-confirm');
		expect(bodiesOf()).toMatchObject([
			{ validate_only: true, etag: ETAG_1 },
			{ validate_only: true, etag: ETAG_2 },
		]);
		expect(find(mounted, 'action-refusal').exists()).toBe(false);
	});

	it('reads the operation when the 409 has none', async () => {
		const mounted = await open('etag-mismatch-no-operation', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'isolation');
		await run(mounted);

		await waitForLazy(() => expect(dryRuns()).toHaveLength(2));
		expect(dryRuns()[1].body).toMatchObject({ etag: ETAG_2 });
		await until(mounted, 'action-operation-changed');
		expect(posted.filter((item) => !item.body.validate_only)).toHaveLength(1);
		expect(checked(mounted, 'isolation')).toBe(false);
	});

	it('keeps the 409 text when the read fails, and drops what was ticked', async () => {
		server.use(
			http.get('*/v1/operations/:operation', () =>
				HttpResponse.json(
					{ code: 503, id: 'dcctl.lock.unavailable', detail: 'no Consul' },
					{ status: 503 },
				),
			),
		);
		const mounted = await open('etag-mismatch-no-operation', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'isolation');
		await run(mounted);

		await until(mounted, 'action-refusal');
		expect(find(mounted, 'action-refusal').text()).toContain(mismatchText);
		expect(find(mounted, 'refusal-read-error').text()).toContain(
			'dcctl.lock.unavailable',
		);
		// What was ticked is gone with the preview it was about.
		expect(find(mounted, 'confirm-isolation').exists()).toBe(false);
		expect(runDisabled(mounted)).toBe(true);
		expect(posted).toHaveLength(2);
	});

	it('stops when the 409 brings the etag that was sent', async () => {
		const mounted = await open('etag-mismatch-same', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'isolation');
		await run(mounted);

		await until(mounted, 'action-refusal');
		expect(find(mounted, 'action-refusal').text()).toContain(mismatchText);
		await flushPromises();
		expect(posted).toHaveLength(2);
		expect(find(mounted, 'action-check-again').exists()).toBe(true);
	});

	it('makes one automatic dry run when two instances answer with different copies', async () => {
		abandonWith((_body, n) =>
			n === 1 ? answerOk() : mismatchBody(`etag-${n}`, String(4 + n)),
		);
		const mounted = await open('ok', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-ok');
		await run(mounted);

		await until(mounted, 'action-refusal');
		await flushPromises();
		expect(find(mounted, 'action-refusal').text()).toContain(mismatchText);
		// Dry run, the real call, one automatic dry run: then the operator decides.
		expect(posted).toHaveLength(3);
		expect(find(mounted, 'action-check-again').exists()).toBe(true);
		expect(runDisabled(mounted)).toBe(true);
	});

	it('does not take an older copy from a 409', async () => {
		abandonWith((_body, n) =>
			n === 1 ? answerOk() : mismatchBody('etag-old', '3'),
		);
		const mounted = await open('ok', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-ok');
		await run(mounted);

		await until(mounted, 'action-refusal');
		expect(posted).toHaveLength(2);
		expect(find(mounted, 'action-operation-changed').exists()).toBe(false);
	});

	it('follows the page after a refusal that is not a 409', async () => {
		const call = gate();
		abandonWith(async (body) => {
			if (body.validate_only) return answerOk();
			await call.opened;
			return HttpResponse.json(
				{ code: 503, id: 'dcctl.leader.unavailable', detail: 'no leader' },
				{ status: 503 },
			);
		});
		const mounted = await open('ok', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-ok');
		await runButton(mounted).trigger('click');
		await waitForLazy(() => expect(posted).toHaveLength(2));

		// The page learns a new version while the call runs: the dialog keeps the one it sent.
		await mounted.wrapper.setProps({
			operation: { ...interrupted, etag: 'etag-9', revision: '6' },
		});
		await flushPromises();
		expect(posted).toHaveLength(2);

		call.release();
		await waitForLazy(() => expect(dryRuns()).toHaveLength(2));
		expect(dryRuns()[1].body).toMatchObject({ etag: 'etag-9' });
		await until(mounted, 'action-operation-changed');
	});

	it('does not offer the action for an operation without its etag', async () => {
		const mounted = await open('ok', {
			kind: 'abandon',
			operation: { ...interrupted, etag: undefined },
		});
		await until(mounted, 'action-no-etag');

		expect(posted).toHaveLength(0);
		expect(runDisabled(mounted)).toBe(true);
		expect(find(mounted, 'action-refusal').exists()).toBe(false);
	});

	it('disables the action when the 409 says the operation is final', async () => {
		const mounted = await open('etag-mismatch-final', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'isolation');
		await run(mounted);

		await until(mounted, 'action-operation-changed');
		expect(find(mounted, 'action-operation-changed').text()).toBe(
			'The operation is now abandoned; there is nothing to abandon.',
		);
		expect(runDisabled(mounted)).toBe(true);
		// No dry run for a final operation, and no second real call.
		expect(bodiesOf()).toHaveLength(2);
		expect(find(mounted, 'action-outcome-confirm').exists()).toBe(false);
	});
});

describe('lost voters of an abandon', () => {
	const openAbandon = (variant: ActionVariant) =>
		open(variant, { kind: 'abandon', operation: interrupted });
	const voterTexts = (mounted: Mounted) =>
		mounted.wrapper
			.findAll('[data-test="lost-voter"]')
			.map((item) => item.text());
	const ticked = (mounted: Mounted) =>
		(
			mounted.wrapper.find('[data-test="confirm-lost_voters"] input')
				.element as HTMLInputElement
		).checked;

	it('shows the voters of the check and the warning, the arbiter by name', async () => {
		const mounted = await openAbandon('lost-voters');
		await until(mounted, 'confirm-lost_voters');

		expect(voterTexts(mounted)).toEqual(['dc_b', 'arbiter']);
		expect(find(mounted, 'lost-voters-warning').text()).toContain(
			'may bring the abandoned write back',
		);
		expect(runDisabled(mounted)).toBe(true);
	});

	it('shows the Consul of stretch for a datacenter voter without a datacenter', async () => {
		const mounted = await openAbandon('lost-voters-stretch');
		await until(mounted, 'confirm-lost_voters');

		expect(voterTexts(mounted)).toEqual(['cluster Consul']);
	});

	it('is refused by the dry run, then goes through with exactly the set shown', async () => {
		const mounted = await openAbandon('lost-voters');
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'lost_voters');
		expect(runDisabled(mounted)).toBe(false);

		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.wrapper.emitted('done')).toHaveLength(1),
		);
		expect(posted).toHaveLength(2);
		expect(posted[0].body).toMatchObject({ validate_only: true });
		expect(posted[0].body).not.toHaveProperty('confirmation');
		expect(posted[1].url).toBe(
			'/dcctl/api/v1/operations/switch-interrupted:abandon',
		);
		expect(posted[1].body).toMatchObject({ validate_only: false });
		expect(posted[1].body.confirmation).toEqual({
			lost_voters: [
				{ type: 'DATACENTER', datacenter: 'datacenters/dc_b' },
				{ type: 'ARBITER' },
			],
		});
	});

	it('clears the tick when a new check brings another set', async () => {
		const mounted = await openAbandon('lost-voters');
		await until(mounted, 'confirm-lost_voters');
		await accept(mounted, 'lost_voters');
		expect(ticked(mounted)).toBe(true);

		// The real call fails for another reason, without a preflight: the tick stays.
		server.use(
			http.post('*/v1/operations/:operation\\:abandon', () =>
				HttpResponse.json(
					{ id: 'dcctl.leader.unavailable', code: 503, detail: 'down' },
					{ status: 503 },
				),
			),
		);
		await run(mounted);
		await until(mounted, 'action-check-again');
		expect(ticked(mounted)).toBe(true);

		server.resetHandlers();
		setActionVariant('lost-voters-stretch');
		await find(mounted, 'action-check-again').trigger('click');
		await waitForLazy(() =>
			expect(voterTexts(mounted)).toEqual(['cluster Consul']),
		);
		expect(ticked(mounted)).toBe(false);
		expect(runDisabled(mounted)).toBe(true);
	});

	it('resets the tick when the real call finds another set, and sends the new one once ticked', async () => {
		const mounted = await openAbandon('lost-voters-changed');
		await until(mounted, 'confirm-lost_voters');
		await accept(mounted, 'lost_voters');

		await run(mounted);
		await waitForLazy(() =>
			expect(find(mounted, 'action-facts-changed').exists()).toBe(true),
		);
		expect(ticked(mounted)).toBe(false);
		expect(runDisabled(mounted)).toBe(true);
		expect(voterTexts(mounted)).toEqual(['dc_b', 'dc_c', 'arbiter']);

		await accept(mounted, 'lost_voters');
		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.wrapper.emitted('done')).toHaveLength(1),
		);
		expect(posted[posted.length - 1].body).toMatchObject({
			confirmation: {
				lost_voters: [
					{ type: 'DATACENTER', datacenter: 'datacenters/dc_b' },
					{ type: 'DATACENTER', datacenter: 'datacenters/dc_c' },
					{ type: 'ARBITER' },
				],
			},
		});
	});
});

describe('unread operation copies', () => {
	const openAbandon = (variant: ActionVariant) =>
		open(variant, { kind: 'abandon', operation: interrupted });
	const openResume = (variant: ActionVariant) =>
		open(variant, { kind: 'resume', operation: interrupted });
	const copyTexts = (mounted: Mounted) =>
		mounted.wrapper
			.findAll('[data-test="unread-copy"]')
			.map((item) => item.text());
	const ticked = (mounted: Mounted, field: string) =>
		(
			mounted.wrapper.find(`[data-test="confirm-${field}"] input`)
				.element as HTMLInputElement
		).checked;

	it('shows the datacenters, the explanation and the checkbox', async () => {
		const mounted = await openAbandon('unread-copies');
		await until(mounted, 'confirm-unread_operation_copies');

		expect(copyTexts(mounted)).toEqual(['dc_c']);
		expect(find(mounted, 'copies-unread_operation_copies').text()).toContain(
			'The copy of the operation in the Consul KV of these datacenters was not read:',
		);
		expect(find(mounted, 'unread-copies-warning').text()).toBe(
			'The action goes on the copies that were read; a change only an unread copy holds is lost. If an unread copy holds the operation finished, it wins once its datacenter answers again, and a resumed run stops.',
		);
		expect(runDisabled(mounted)).toBe(true);
	});

	it.each(['abandon', 'resume'] as const)(
		'sends exactly the set with the etag on %s',
		async (kind) => {
			const mounted = await open('unread-copies', {
				kind,
				operation: interrupted,
			});
			await until(mounted, 'action-outcome-confirm');
			expect(posted[0].body).not.toHaveProperty('confirmation');
			await accept(mounted, 'unread_operation_copies');
			expect(runDisabled(mounted)).toBe(false);

			await run(mounted);
			await waitForLazy(() =>
				expect(mounted.wrapper.emitted('done')).toHaveLength(1),
			);
			expect(posted).toHaveLength(2);
			expect(posted[1].body).toMatchObject({
				validate_only: false,
				etag: ETAG_1,
				confirmation: { unread_operation_copies: ['datacenters/dc_c'] },
			});
		},
	);

	it('resets the tick when the real call finds another set, and sends the new one once ticked', async () => {
		const mounted = await openAbandon('unread-copies-changed');
		await until(mounted, 'confirm-unread_operation_copies');
		await accept(mounted, 'unread_operation_copies');

		await run(mounted);
		await waitForLazy(() =>
			expect(find(mounted, 'action-facts-changed').exists()).toBe(true),
		);
		expect(ticked(mounted, 'unread_operation_copies')).toBe(false);
		expect(runDisabled(mounted)).toBe(true);
		expect(copyTexts(mounted)).toEqual(['dc_b', 'dc_c']);

		await accept(mounted, 'unread_operation_copies');
		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.wrapper.emitted('done')).toHaveLength(1),
		);
		expect(posted[posted.length - 1].body).toMatchObject({
			confirmation: {
				unread_operation_copies: ['datacenters/dc_b', 'datacenters/dc_c'],
			},
		});
	});

	it('blocks when the checks carry different sets', async () => {
		const check = (copies: string[]) => ({
			id: 'op.copies_read',
			result: 'FAIL',
			effect: 'CONFIRM',
			confirmation: 'unread_operation_copies',
			unread_operation_copies: copies,
		});
		server.use(
			http.post('*/v1/operations/:operation\\:abandon', () =>
				HttpResponse.json(
					{
						code: 400,
						id: 'dcctl.confirmation.required',
						preflight: {
							checks: [
								check(['datacenters/dc_b']),
								check(['datacenters/dc_c']),
							],
							steps: [],
							mode: 'QUORUM',
						},
					},
					{ status: 400 },
				),
			),
		);
		const mounted = await openAbandon('unread-copies');
		await until(mounted, 'action-cannot-confirm');

		expect(find(mounted, 'confirm-unread_operation_copies').exists()).toBe(
			false,
		);
		expect(runDisabled(mounted)).toBe(true);
	});

	it('asks both confirmations and sends both', async () => {
		const mounted = await openAbandon('unread-copies-and-voters');
		await until(mounted, 'confirm-unread_operation_copies');
		await until(mounted, 'confirm-lost_voters');
		expect(copyTexts(mounted)).toEqual(['dc_c']);

		await accept(mounted, 'lost_voters');
		expect(runDisabled(mounted)).toBe(true);
		await accept(mounted, 'unread_operation_copies');
		expect(runDisabled(mounted)).toBe(false);

		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.wrapper.emitted('done')).toHaveLength(1),
		);
		expect(posted[1].body.confirmation).toEqual({
			lost_voters: [
				{ type: 'DATACENTER', datacenter: 'datacenters/dc_b' },
				{ type: 'ARBITER' },
			],
			unread_operation_copies: ['datacenters/dc_c'],
		});
	});

	it('shows the refusal of a resume with an undecodable copy, with no confirmation', async () => {
		const mounted = await openResume('copy-undecodable');
		await until(mounted, 'action-refusal');

		expect(find(mounted, 'action-refusal').text()).toContain(
			'Another operation is running or interrupted.',
		);
		expect(find(mounted, 'action-confirmations').exists()).toBe(false);
		expect(find(mounted, 'confirm-unread_operation_copies').exists()).toBe(
			false,
		);
		// An unrelated operation is not linked: the server names none.
		expect(find(mounted, 'refusal-operation').exists()).toBe(false);
		expect(find(mounted, 'check-coord.no_other_operation').exists()).toBe(true);
		expect(runDisabled(mounted)).toBe(true);
	});

	it('asks for the copies on an abandon with an undecodable copy', async () => {
		const mounted = await openAbandon('copy-undecodable');
		await until(mounted, 'confirm-unread_operation_copies');
		expect(find(mounted, 'action-refusal').exists()).toBe(false);
	});

	it('looks again once when the lock finds other copies, and keeps the other ticks and the plan', async () => {
		const mounted = await openAbandon('unread-copies-narrow');
		await until(mounted, 'confirm-unread_operation_copies');
		await accept(mounted, 'lost_voters');
		await accept(mounted, 'unread_operation_copies');
		expect(
			mounted.wrapper.findAll('[data-test="action-plan-step"]').length,
		).toBe(6);

		await run(mounted);
		await waitForLazy(() =>
			expect(find(mounted, 'action-facts-changed').exists()).toBe(true),
		);
		// dry run, real call, one automatic dry run; nothing is sent on its own.
		expect(posted.map((entry) => entry.body.validate_only)).toEqual([
			true,
			false,
			true,
		]);
		expect(posted[2].body).not.toHaveProperty('confirmation');
		expect(copyTexts(mounted)).toEqual(['dc_b', 'dc_c']);
		expect(ticked(mounted, 'unread_operation_copies')).toBe(false);
		expect(ticked(mounted, 'lost_voters')).toBe(true);
		expect(
			mounted.wrapper.findAll('[data-test="action-plan-step"]').length,
		).toBe(6);
		expect(runDisabled(mounted)).toBe(true);

		await accept(mounted, 'unread_operation_copies');
		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.wrapper.emitted('done')).toHaveLength(1),
		);
		expect(posted[3].body.confirmation).toMatchObject({
			unread_operation_copies: ['datacenters/dc_b', 'datacenters/dc_c'],
		});
	});

	it('resets the tick when only the statuses of the same set change', async () => {
		const mounted = await openAbandon('unread-copies-status');
		await until(mounted, 'confirm-unread_operation_copies');
		await accept(mounted, 'unread_operation_copies');

		await run(mounted);
		await waitForLazy(() =>
			expect(find(mounted, 'action-facts-changed').exists()).toBe(true),
		);
		expect(copyTexts(mounted)).toEqual(['dc_c']);
		expect(ticked(mounted, 'unread_operation_copies')).toBe(false);
		expect(runDisabled(mounted)).toBe(true);
	});
});

describe('facts that changed after a confirmation was given', () => {
	const discardBodies = () =>
		posted
			.map(
				(entry) =>
					(
						entry.body.confirmation as
							| { max_discard_bytes?: string }
							| undefined
					)?.max_discard_bytes,
			)
			.filter((value) => value !== undefined);

	it('drops the accepted amount when a refusal brings a larger one, and sends only what was shown', async () => {
		const mounted = await open('lock-busy-grew', {
			kind: 'demote',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-outcome-confirm');
		expect(find(mounted, 'confirm-max_discard_bytes').text()).toContain('1 kB');
		await typeName(mounted, 'dc_b');
		await accept(mounted, 'max_discard_bytes');
		expect(runDisabled(mounted)).toBe(false);

		await run(mounted);

		await until(mounted, 'action-facts-changed');
		expect(find(mounted, 'action-refusal').text()).toContain(
			'lock of the operations',
		);
		// The refusal carried a preflight with 5 GB: the tick is gone and the new amount is shown.
		expect(find(mounted, 'action-pending').text()).toContain('4.7 GB');
		expect(find(mounted, 'confirm-max_discard_bytes').exists()).toBe(false);
		expect(runDisabled(mounted)).toBe(true);
		expect(discardBodies()).toEqual(['1024']);
	});

	it('does not send the old tick with the new amount after checking again', async () => {
		const mounted = await open('lock-busy-grew', {
			kind: 'demote',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-outcome-confirm');
		await typeName(mounted, 'dc_b');
		await accept(mounted, 'max_discard_bytes');
		await run(mounted);
		await until(mounted, 'action-facts-changed');

		await find(mounted, 'action-check-again').trigger('click');
		await waitForLazy(() =>
			expect(find(mounted, 'action-refusal').exists()).toBe(false),
		);
		await until(mounted, 'action-outcome-confirm');

		expect(find(mounted, 'confirm-max_discard_bytes').text()).toContain(
			'4.7 GB',
		);
		expect(runDisabled(mounted)).toBe(true);
		// Only the amount of the first tick was ever sent.
		expect(discardBodies()).toEqual(['1024']);

		await accept(mounted, 'max_discard_bytes');
		expect(runDisabled(mounted)).toBe(false);
	});
});

describe('refusals of the real call', () => {
	it('shows a preflight that failed after the dry run passed, and checks again', async () => {
		const mounted = await open('preflight-failed-real', {
			kind: 'switch',
			datacenter: 'dc_b',
		});
		await until(mounted, 'action-outcome-ok');
		await typeName(mounted, 'dc_b');

		await run(mounted);

		await until(mounted, 'action-outcome-blocked');
		expect(find(mounted, 'check-patroni.target_lag').exists()).toBe(true);
		expect(runDisabled(mounted)).toBe(true);

		setActionVariant('ok');
		await find(mounted, 'action-check-again').trigger('click');
		await until(mounted, 'action-outcome-ok');
		expect(find(mounted, 'action-refusal').exists()).toBe(false);
		expect(runDisabled(mounted)).toBe(false);
	});

	it('words an operation that is no longer interrupted, and checks again', async () => {
		const mounted = await open('not-interrupted', {
			kind: 'abandon',
			operation: interrupted,
		});
		await until(mounted, 'action-outcome-ok');

		await run(mounted);

		await until(mounted, 'action-refusal');
		expect(find(mounted, 'action-refusal').text()).toContain(
			'The operation is not interrupted.',
		);
		expect(find(mounted, 'refusal-metadata').text()).toContain(
			'State: RUNNING',
		);
		expect(runDisabled(mounted)).toBe(true);

		setActionVariant('ok');
		await find(mounted, 'action-check-again').trigger('click');
		await until(mounted, 'action-outcome-ok');
		expect(find(mounted, 'action-refusal').exists()).toBe(false);
	});

	it('leaves a 401 to the login redirect: no refusal in the dialog', async () => {
		server.use(
			http.post('*/v1/datacenters/:dc\\:markRecovered', () =>
				HttpResponse.json(
					{ id: 'dcctl.auth.required', code: 401, detail: 'sign in' },
					{ status: 401 },
				),
			),
		);
		const mounted = await open('ok', {
			kind: 'markRecovered',
			datacenter: 'dc_b',
		});
		await waitForLazy(() =>
			expect(useAuthStore(mounted.pinia).isAuthenticated).toBe(false),
		);
		expect(find(mounted, 'action-refusal').exists()).toBe(false);
		expect(find(mounted, 'action-outcome-ok').exists()).toBe(false);
	});
});

describe('confirmations the dialog cannot give', () => {
	it('blocks the action and says why when a confirm check names an unknown confirmation', async () => {
		server.use(
			http.post('*/v1/datacenters/:dc\\:switch', () =>
				HttpResponse.json(
					{
						id: 'dcctl.confirmation.required',
						code: 400,
						detail: 'needs a confirmation',
						preflight: {
							mode: 'QUORUM',
							checks: [
								{
									id: 'future.check',
									result: 'FAIL',
									effect: 'CONFIRM',
									confirmation: 'something_new',
									detail: 'needs something new',
								},
							],
						},
					},
					{ status: 400 },
				),
			),
		);
		const mounted = await open('ok', { kind: 'switch', datacenter: 'dc_b' });
		await until(mounted, 'action-cannot-confirm');

		await typeName(mounted, 'dc_b');
		expect(runDisabled(mounted)).toBe(true);
		expect(find(mounted, 'check-future.check').text()).toContain(
			'needs something new',
		);
	});

	it('says why when the name to type is not known', async () => {
		setActionVariant('confirmation');
		const mounted = await open('confirmation', {
			kind: 'resume',
			operation: { ...interrupted, target: undefined },
		});
		await until(mounted, 'action-outcome-confirm');

		expect(find(mounted, 'action-no-target-name').exists()).toBe(true);
		expect(find(mounted, 'action-typed').exists()).toBe(false);
		expect(runDisabled(mounted)).toBe(true);
	});
});

describe('chooseRecord', () => {
	const NOW = Date.parse('2026-12-01T10:00:00Z');
	const splitStatus = () => buildStatus('payload-split', NOW);

	const openChoose = async (variant: ActionVariant = 'ok') => {
		const mounted = await open(variant, { kind: 'chooseRecord' });
		useStatusStore(mounted.pinia).status = splitStatus();
		await flushPromises();
		return mounted;
	};

	it('waits for a payload, then sends it with the other payloads as the discarded ones', async () => {
		const mounted = await openChoose();
		await until(mounted, 'action-payloads');
		expect(posted).toHaveLength(0);
		expect(runDisabled(mounted)).toBe(true);

		await find(mounted, 'payload-0').setValue(true);
		await until(mounted, 'action-outcome-confirm');
		expect(posted[0].url).toBe('/dcctl/api/v1/datacenters:chooseStateRecord');
		const split = splitStatus().payload_split_records ?? [];
		expect(posted[0].body).toMatchObject({
			validate_only: true,
			record: { generation: '7', patroni_timeline: '5' },
		});
		expect(posted[0].body.confirmation).toBeUndefined();

		// What is lost is listed, with its voters.
		expect(find(mounted, 'records-discarded_records').text()).toContain(
			'arbiter',
		);
		expect(runDisabled(mounted)).toBe(true);
		await accept(mounted, 'discarded_records');
		// Like an isolation confirmation, the choice is typed: the datacenter the kept record makes active.
		expect(find(mounted, 'action-typed').text()).toContain(
			'Type dc_a to confirm',
		);
		expect(runDisabled(mounted)).toBe(true);
		await typeName(mounted, 'dc_a');
		expect(runDisabled(mounted)).toBe(false);

		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.router.currentRoute.value.name).toBe('operation'),
		);
		expect(posted[1].body).toMatchObject({
			validate_only: false,
			record: { patroni_timeline: '5' },
			confirmation: { discarded_records: [split[1]] },
		});
		expect(posted[1].body.request_id).toBe(posted[0].body.request_id);
	});

	it('drops the acceptance and says so when the status brings another payload', async () => {
		const mounted = await openChoose();
		await until(mounted, 'action-payloads');
		await find(mounted, 'payload-0').setValue(true);
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'discarded_records');
		await typeName(mounted, 'dc_a');
		expect(runDisabled(mounted)).toBe(false);

		const current = splitStatus();
		const first = current.payload_split_records?.[0] as StateRecord;
		useStatusStore(mounted.pinia).status = {
			...current,
			payload_split_records: [
				...(current.payload_split_records ?? []),
				{
					...first,
					patroni_timeline: '9',
					voters: [{ type: 'DATACENTER', datacenter: 'datacenters/dc_b' }],
				},
			],
		};
		await flushPromises();

		expect(find(mounted, 'action-facts-changed').exists()).toBe(true);
		expect(runDisabled(mounted)).toBe(true);
	});

	it('cannot run once the chosen payload is gone from the status', async () => {
		const mounted = await openChoose();
		await until(mounted, 'action-payloads');
		await find(mounted, 'payload-0').setValue(true);
		await until(mounted, 'action-outcome-confirm');

		useStatusStore(mounted.pinia).status = buildStatus('normal');
		await flushPromises();

		expect(find(mounted, 'action-record-gone').exists()).toBe(true);
		expect(runDisabled(mounted)).toBe(true);
	});

	it('groups the payloads by record', async () => {
		const mounted = await openChoose();
		await until(mounted, 'action-payloads');

		const group = find(mounted, 'payload-group-effective');
		expect(group.exists()).toBe(true);
		expect(group.findAll('input[type="radio"]')).toHaveLength(2);
	});

	it.each([
		['without an error id', 'not-implemented'],
		['with an empty body', 'not-implemented-empty'],
	] as const)(
		'shows a 501 %s as a clear refusal, not a crash',
		async (_name, variant) => {
			const mounted = await openChoose(variant);
			await until(mounted, 'action-payloads');
			await find(mounted, 'payload-0').setValue(true);
			await until(mounted, 'action-refusal');

			expect(find(mounted, 'action-refusal').text()).toContain(
				'The server does not support this action yet.',
			);
			expect(runDisabled(mounted)).toBe(true);
		},
	);

	it('shows the record need without a warning when the dry run itself asks for it', async () => {
		setStatusVariant('payload-split');
		const mounted = await openChoose('record-confirmation-dry-run');
		await until(mounted, 'action-payloads');
		await find(mounted, 'payload-0').setValue(true);
		await until(mounted, 'confirm-discarded_records');
		await flushPromises();

		expect(find(mounted, 'action-facts-changed').exists()).toBe(false);
		expect(find(mounted, 'records-discarded_records').exists()).toBe(true);
		await accept(mounted, 'discarded_records');
		await typeName(mounted, 'dc_a');
		expect(runDisabled(mounted)).toBe(false);
	});

	it('asks again when the real call finds other records than the ones accepted', async () => {
		setStatusVariant('payload-split');
		const mounted = await openChoose('record-confirmation-required');
		await until(mounted, 'action-payloads');
		await find(mounted, 'payload-0').setValue(true);
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'discarded_records');
		await typeName(mounted, 'dc_a');
		expect(runDisabled(mounted)).toBe(false);

		await run(mounted);
		await waitForLazy(() =>
			expect(find(mounted, 'action-facts-changed').exists()).toBe(true),
		);
		expect(posted).toHaveLength(2);
		expect(
			(
				mounted.wrapper.find('[data-test="confirm-discarded_records"] input')
					.element as HTMLInputElement
			).checked,
		).toBe(false);
		expect(runDisabled(mounted)).toBe(true);

		await accept(mounted, 'discarded_records');
		expect(runDisabled(mounted)).toBe(false);
	});
});

describe('reseed', () => {
	const NOW = Date.parse('2026-12-01T10:00:00Z');
	const openReseed = async (variant: ActionVariant = 'ok') => {
		const mounted = await open(variant, { kind: 'reseed', datacenter: 'dc_b' });
		useStatusStore(mounted.pinia).status = buildStatus('voter-lost', NOW);
		await flushPromises();
		return mounted;
	};

	it('copies the only uncommitted record as the confirmation', async () => {
		const mounted = await openReseed();
		await until(mounted, 'action-outcome-confirm');

		expect(find(mounted, 'action-title').text()).toBe(
			'Reseed the voter of dc_b',
		);
		expect(posted[0].url).toBe('/dcctl/api/v1/datacenters/dc_b:reseedVoter');
		expect(runDisabled(mounted)).toBe(true);
		await accept(mounted, 'reseed_record');
		await run(mounted);
		await waitForLazy(() =>
			expect(mounted.router.currentRoute.value.name).toBe('operation'),
		);

		// An exact copy of the source record, as the status returned it.
		const expected = buildStatus('voter-lost', NOW).uncommitted_records?.[0];
		expect(posted[1].body.confirmation).toEqual({
			reseed_record: JSON.parse(JSON.stringify(expected)),
		});
		expect(find(mounted, 'action-typed').exists()).toBe(false);
	});

	it('copies the effective record when there is one', async () => {
		const mounted = await open('ok', { kind: 'reseed', datacenter: 'dc_b' });
		const status = {
			...buildStatus('voter-lost', NOW),
			effective_record: buildStatus('normal', NOW).effective_record,
			uncommitted_records: [],
		};
		useStatusStore(mounted.pinia).status = status;
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'reseed_record');
		await run(mounted);
		await waitForLazy(() => expect(posted).toHaveLength(2));

		expect(posted[1].body.confirmation).toEqual({
			reseed_record: JSON.parse(JSON.stringify(status.effective_record)),
		});
	});

	it('cannot run once the voter holds its record again', async () => {
		const mounted = await openReseed();
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'reseed_record');

		useStatusStore(mounted.pinia).status = buildStatus('normal', NOW);
		await flushPromises();

		expect(find(mounted, 'action-record-gone').exists()).toBe(true);
		expect(runDisabled(mounted)).toBe(true);
	});

	it.each([
		['without an error id', 'not-implemented'],
		['with an empty body', 'not-implemented-empty'],
	] as const)('shows a 501 %s as a clear refusal', async (_name, variant) => {
		const mounted = await openReseed(variant);
		await until(mounted, 'action-refusal');

		expect(find(mounted, 'action-refusal').text()).toContain(
			'The server does not support this action yet.',
		);
	});

	it('shows the record need without a warning when the dry run itself asks for it', async () => {
		setStatusVariant('voter-lost');
		const mounted = await openReseed('record-confirmation-dry-run');
		await until(mounted, 'confirm-reseed_record');
		await flushPromises();

		expect(find(mounted, 'action-facts-changed').exists()).toBe(false);
		expect(find(mounted, 'records-reseed_record').exists()).toBe(true);
		await accept(mounted, 'reseed_record');
		expect(runDisabled(mounted)).toBe(false);
	});

	it('asks again when the real call finds other records than the one accepted', async () => {
		setStatusVariant('voter-lost');
		const mounted = await openReseed('record-confirmation-required');
		await until(mounted, 'action-outcome-confirm');
		await accept(mounted, 'reseed_record');

		await run(mounted);
		await waitForLazy(() =>
			expect(find(mounted, 'action-facts-changed').exists()).toBe(true),
		);
		expect(
			(
				mounted.wrapper.find('[data-test="confirm-reseed_record"] input')
					.element as HTMLInputElement
			).checked,
		).toBe(false);
		expect(runDisabled(mounted)).toBe(true);

		await accept(mounted, 'reseed_record');
		expect(runDisabled(mounted)).toBe(false);
	});
});
