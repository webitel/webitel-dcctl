<template>
  <dl
    class="state-record typo-body-1"
    data-test="state-record"
  >
    <dt>{{ $t('dcctl.record.generation') }}</dt>
    <dd data-test="record-generation">
      {{ record.generation }}<template v-if="record.revision"> · {{ $t('dcctl.record.revisionValue', { revision: record.revision }) }}</template>
    </dd>

    <dt>{{ $t('dcctl.record.activeDatacenter') }}</dt>
    <dd data-test="record-active">{{ resourceId(record.active_datacenter) || $t('dcctl.record.none') }}</dd>

    <dt>{{ $t('dcctl.overview.coordination.forced') }}</dt>
    <dd data-test="record-forced">
      {{ record.forced ? $t('dcctl.overview.coordination.forcedYes') : $t('dcctl.overview.coordination.forcedNo') }}
    </dd>

    <template v-if="record.operation">
      <dt>{{ $t('dcctl.record.operation') }}</dt>
      <dd data-test="record-operation">{{ resourceId(record.operation) }}</dd>
    </template>

    <template v-if="record.patroni_timeline">
      <dt>{{ $t('dcctl.record.timeline') }}</dt>
      <dd data-test="record-timeline">{{ record.patroni_timeline }}</dd>
    </template>

    <template v-if="record.needs_recovery_datacenters?.length">
      <dt>{{ $t('dcctl.record.needsRecovery') }}</dt>
      <dd data-test="record-needs-recovery">
        {{ record.needs_recovery_datacenters.map(resourceId).join(', ') }}
      </dd>
    </template>

    <template v-if="record.update_time">
      <dt>{{ $t('dcctl.record.updateTime') }}</dt>
      <dd data-test="record-time">{{ formatTime(record.update_time) }}</dd>
    </template>

    <template v-if="record.voters?.length">
      <dt>{{ $t('dcctl.record.voters') }}</dt>
      <dd data-test="record-voters">{{ voterList }}</dd>
    </template>
  </dl>
</template>

<script setup lang="ts">
import { computed } from 'vue';

import type { WebitelDcctlV1StateRecord as StateRecord } from '@/api/gen/_models';
import { useTimeText } from '@/composables/useTimeText';
import { useVoterText } from '@/composables/useVoterText';
import { resourceId } from '@/utils/datacenterSummary';

const props = defineProps<{ record: StateRecord }>();

const formatTime = useTimeText();
const voterText = useVoterText();

const voterList = computed(() =>
	(props.record.voters ?? []).map(voterText).join(', '),
);
</script>

<style scoped>
.state-record {
  display: grid;
  grid-template-columns: max-content 1fr;
  gap: var(--spacing-2xs) var(--spacing-md);
  margin: 0;
}

.state-record dd {
  margin: 0;
}
</style>
