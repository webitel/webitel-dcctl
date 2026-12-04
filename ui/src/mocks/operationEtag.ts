import type { WebitelDcctlV1Operation as Operation } from '@/api/gen/_models';

/*
 * The version of a mocked operation. A write by "someone else" changes it, and
 * every read after that (Get, Watch, a 409) shows the new version, as the server does.
 */
type Written = Pick<Operation, 'etag' | 'revision' | 'state'>;

const written = new Map<string, Written>();

/** The etag the operation has until someone writes it. */
export const initialEtag = (id: string) => `etag-${id}`;

/** The etag after the first write. */
export const writtenEtag = (id: string) => `etag-${id}-2`;

export const currentEtag = (id: string) =>
	written.get(id)?.etag ?? initialEtag(id);

/** Someone else wrote the operation: a new etag and revision, and the state when it changed. */
export const writeMockOperation = (id: string, state?: Operation['state']) => {
	if (written.has(id)) return;
	written.set(id, { etag: writtenEtag(id), revision: '6', state });
};

export const resetMockOperationWrites = () => written.clear();

/** The operation with its version. */
export const versioned = (id: string, operation: Operation): Operation => ({
	etag: initialEtag(id),
	revision: '5',
	...operation,
	...written.get(id),
	state: written.get(id)?.state ?? operation.state,
});
