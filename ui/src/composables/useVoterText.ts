import { useI18n } from 'vue-i18n';

import type { WebitelDcctlV1VoterRef as VoterRef } from '@/api/gen/_models';
import { voterText } from '@/utils/stateRecords';

/** A voter as a short text: `dc_a`, `arbiter`, the cluster-wide Consul of stretch. */
export const useVoterText = () => {
	const { t } = useI18n();
	return (voter: Partial<VoterRef>): string =>
		voterText(voter, {
			arbiter: t('dcctl.overview.alarms.arbiter'),
			consul: t('dcctl.record.clusterConsul'),
		});
};
