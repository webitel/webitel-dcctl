import type {
	WebitelDcctlV1Confirmation as Confirmation,
	WebitelDcctlV1Operation as Operation,
	WebitelDcctlV1StateRecord as StateRecord,
} from '@/api/gen/_models';
import { getDatacenterService } from '@/api/gen/datacenter-service/datacenter-service';
import { getOperationService } from '@/api/gen/operation-service/operation-service';
import type { ActionKind } from '@/utils/actionAvailability';

/** What an action acts on. Ids, not resource names: `dc_b`, `0b9f…`. */
export interface ActionTarget {
	kind: ActionKind;
	/** Datacenter actions: the target datacenter. */
	datacenter?: string;
	/** `resolve`: the datacenter whose record wins. */
	winner?: string;
	/** `chooseRecord`: the payload to keep, as the status returned it. */
	record?: StateRecord;
	/** `resume` and `abandon`. */
	operation?: string;
	/** `resume` and `abandon`: the etag of the operation the operator saw. Required there. */
	etag?: string;
}

export interface ActionCall {
	validate_only: boolean;
	confirmation?: Confirmation;
	/** Idempotency key; `resume` and `abandon` have none. */
	request_id?: string;
}

/** The server rejects an action on an operation without the etag; so does the client, before it sends one. */
const requireEtag = (target: ActionTarget): string => {
	if (!target.etag)
		throw new Error(`${target.kind} needs the etag of the operation`);
	return target.etag;
};

const datacenterName = (id: string | undefined) => `datacenters/${id ?? ''}`;

/** Sends the action to its endpoint. A `validate_only` call returns the operation without a name. */
export const callAction = (
	target: ActionTarget,
	{ validate_only, confirmation, request_id }: ActionCall,
	signal?: AbortSignal,
): Promise<Operation> => {
	const options = { signal };
	const body = { validate_only, confirmation, request_id };
	const dc = getDatacenterService();
	const operations = getOperationService();
	switch (target.kind) {
		case 'switch':
			return dc.switchDatacenter(target.datacenter ?? '', body, options);
		case 'failover':
			return dc.failoverDatacenter(target.datacenter ?? '', body, options);
		case 'demote':
			return dc.demoteDatacenter(target.datacenter ?? '', body, options);
		case 'repoint':
			return dc.repointDatacenter(target.datacenter ?? '', body, options);
		case 'markRecovered':
			return dc.markDatacenterRecovered(target.datacenter ?? '', body, options);
		case 'syncApps':
			return dc.syncApps(body, options);
		case 'initArbiter':
			return dc.initializeArbiter(body, options);
		case 'resolve':
			return dc.resolveConflict(
				{ ...body, winner: datacenterName(target.winner) },
				options,
			);
		case 'chooseRecord':
			return dc.chooseStateRecord(
				{ ...body, record: target.record as StateRecord },
				options,
			);
		case 'reseed':
			return dc.reseedVoter(target.datacenter ?? '', body, options);
		case 'resume':
			return operations.resumeOperation(
				target.operation ?? '',
				{ validate_only, confirmation, etag: requireEtag(target) },
				options,
			);
		case 'abandon':
			return operations.abandonOperation(
				target.operation ?? '',
				{ validate_only, confirmation, etag: requireEtag(target) },
				options,
			);
	}
};
