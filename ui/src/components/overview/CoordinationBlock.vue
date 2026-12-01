<template>
  <section
    id="coordination"
    class="coordination"
  >
    <h2 class="typo-heading-3">{{ $t('dcctl.overview.coordination.title') }}</h2>
    <dl class="coordination__facts typo-body-1">
      <dt>{{ $t('dcctl.overview.coordination.generation') }}</dt>
      <dd data-test="generation">{{ status?.generation }}</dd>

      <dt>{{ $t('dcctl.overview.coordination.forced') }}</dt>
      <dd>
        <wt-chip
          :color="toChipColor(status?.forced ? 'red' : 'gray')"
          data-test="forced"
        >
          {{ status?.forced
            ? $t('dcctl.overview.coordination.forcedYes')
            : $t('dcctl.overview.coordination.forcedNo') }}
        </wt-chip>
      </dd>

      <dt>{{ $t('dcctl.overview.coordination.quorum') }}</dt>
      <dd>
        <wt-chip
          v-if="status?.quorum"
          :color="toChipColor(quorumColor)"
          data-test="quorum"
        >
          {{ quorumText }}
        </wt-chip>
        <span
          v-else
          data-test="quorum"
        >{{ $t('dcctl.overview.coordination.noData') }}</span>
      </dd>

      <dt>{{ $t('dcctl.record.activeDatacenter') }}</dt>
      <dd data-test="active-datacenter">{{ resourceId(status?.active_datacenter) || $t('dcctl.overview.coordination.noData') }}</dd>

      <dt>{{ $t('dcctl.record.timeline') }}</dt>
      <dd data-test="timeline">{{ status?.patroni_timeline || $t('dcctl.overview.coordination.noData') }}</dd>

      <template v-if="status?.needs_recovery_datacenters?.length">
        <dt>{{ $t('dcctl.record.needsRecovery') }}</dt>
        <dd data-test="needs-recovery">{{ status.needs_recovery_datacenters.map(resourceId).join(', ') }}</dd>
      </template>

      <dt>{{ $t('dcctl.record.updateTime') }}</dt>
      <dd data-test="update-time">{{ status?.update_time ? formatTime(status.update_time) : $t('dcctl.overview.coordination.noData') }}</dd>

      <dt>{{ $t('dcctl.overview.coordination.profile') }}</dt>
      <dd>{{ enumLabel('profileName', status?.profile) }}</dd>

      <dt>{{ $t('dcctl.overview.coordination.lease') }}</dt>
      <dd data-test="lease">{{ leaseText }}</dd>
    </dl>

    <div
      v-if="initAvailability.visible"
      class="coordination__actions"
    >
      <action-button
        kind="initArbiter"
        :availability="initAvailability"
        color="primary"
        @click="initializing = true"
      />
    </div>
    <action-dialog
      v-if="initializing"
      kind="initArbiter"
      @close="initializing = false"
    />

    <section
      v-if="status?.conflict_records?.length"
      class="coordination__records"
      data-test="conflict-records"
    >
      <wt-message color="error">
        <strong>{{ $t('dcctl.record.conflict.title') }}</strong>
        <div>{{ $t('dcctl.record.conflict.blocks') }}</div>
      </wt-message>
      <div
        v-for="(record, index) in status.conflict_records"
        :key="index"
        class="coordination__record coordination__record--bad"
      >
        <state-record-view :record="record" />
      </div>
    </section>

    <section
      v-if="status?.payload_split_records?.length"
      class="coordination__records"
      data-test="payload-split-records"
    >
      <wt-message color="error">
        <strong>{{ $t('dcctl.record.split.title') }}</strong>
        <div>{{ $t('dcctl.record.split.blocks') }}</div>
      </wt-message>
      <div
        v-for="(record, index) in status.payload_split_records"
        :key="index"
        class="coordination__record coordination__record--bad"
      >
        <state-record-view :record="record" />
      </div>
      <div class="coordination__actions">
        <action-button
          kind="chooseRecord"
          :availability="chooseAvailability"
          color="primary"
          @click="choosing = true"
        />
      </div>
    </section>
    <action-dialog
      v-if="choosing"
      kind="chooseRecord"
      @close="choosing = false"
    />

    <section
      v-if="status?.effective_record"
      class="coordination__records"
      data-test="effective-record"
    >
      <h3 class="typo-heading-4">{{ $t('dcctl.record.effective') }}</h3>
      <div class="coordination__record">
        <state-record-view :record="status.effective_record" />
      </div>
    </section>

    <section
      v-if="status?.uncommitted_records?.length"
      class="coordination__records"
      data-test="uncommitted-records"
    >
      <wt-message color="warn">
        <strong>{{ $t('dcctl.record.uncommitted.title') }}</strong>
        <div>{{ $t('dcctl.record.uncommitted.hint') }}</div>
      </wt-message>
      <div
        v-for="(record, index) in status.uncommitted_records"
        :key="index"
        class="coordination__record coordination__record--warn"
      >
        <state-record-view :record="record" />
      </div>
    </section>

    <h3 class="typo-heading-4">{{ $t('dcctl.overview.coordination.voters') }}</h3>
    <wt-table
      :headers="voterHeaders"
      :data="voters"
      :row-class="() => 'voter-row'"
      :sortable="false"
    >
      <template #name="{ item }">
        <span class="typo-body-1">{{ item.name }}</span>
      </template>
      <template #reachable="{ item }">
        <wt-chip :color="toChipColor(item.reachable ? 'green' : 'red')">
          {{ item.reachable
            ? $t('dcctl.overview.coordination.reachable')
            : $t('dcctl.overview.coordination.unreachable') }}
        </wt-chip>
      </template>
    </wt-table>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue';
import { useI18n } from 'vue-i18n';

import ActionButton from '@/components/action/ActionButton.vue';
import ActionDialog from '@/components/action/ActionDialog.vue';
import StateRecordView from '@/components/status/StateRecordView.vue';
import { useAgeText } from '@/composables/useAgeText';
import { useEnumLabel } from '@/composables/useEnumLabel';
import { useTimeText } from '@/composables/useTimeText';
import { useVoterText } from '@/composables/useVoterText';
import { useStatusStore } from '@/stores/status';
import { actionAvailability } from '@/utils/actionAvailability';
import { durationSeconds } from '@/utils/dataAge';
import { resourceId } from '@/utils/datacenterSummary';
import { type StatusColor, toChipColor } from '@/utils/statusMapping';

const store = useStatusStore();
const { t } = useI18n();
const enumLabel = useEnumLabel();
const ageText = useAgeText();
const formatTime = useTimeText();
const voterText = useVoterText();

const status = computed(() => store.status);

const initializing = ref(false);
const initAvailability = computed(() =>
	actionAvailability('initArbiter', { status: status.value }),
);

const choosing = ref(false);
const chooseAvailability = computed(() =>
	actionAvailability('chooseRecord', { status: status.value }),
);

/** No majority, or only a forced write possible, is an emergency. */
const quorumColor = computed<StatusColor>(() => {
	const quorum = status.value?.quorum;
	return quorum?.available && quorum.mode !== 'FORCED_ONLY' ? 'green' : 'red';
});

const quorumText = computed(() => {
	const quorum = status.value?.quorum;
	if (!quorum) return '';
	const counts = t('dcctl.overview.coordination.quorumValue', {
		reachable: quorum.reachable_count ?? 0,
		total: quorum.total_count ?? 0,
		required: quorum.required_count ?? 0,
	});
	return `${enumLabel('quorumMode', quorum.mode)}: ${counts}`;
});

const leaseText = computed(() => {
	const lease = status.value?.lease;
	if (!lease?.holder) return t('dcctl.overview.coordination.noData');
	const age = durationSeconds(lease.age);
	return [
		t('dcctl.overview.coordination.leaseHolder', {
			holder: resourceId(lease.holder),
		}),
		age === null
			? ''
			: t('dcctl.overview.coordination.leaseAge', { age: ageText(age) }),
		lease.lost ? t('dcctl.overview.coordination.leaseLost') : '',
	]
		.filter(Boolean)
		.join(', ');
});

const voterHeaders = computed(() => [
	{ value: 'name', text: t('dcctl.overview.coordination.voter') },
	{ value: 'reachable', text: t('dcctl.overview.coordination.reachable') },
	{ value: 'generation', text: t('dcctl.overview.coordination.generation') },
	{ value: 'active', text: t('dcctl.overview.coordination.active') },
]);

const voters = computed(() =>
	(status.value?.voters ?? []).map((voter, index) => ({
		id: index,
		name: voterText(voter),
		reachable: voter.reachable,
		generation: voter.generation,
		active: resourceId(voter.active_datacenter),
	})),
);
</script>

<style scoped>
.coordination {
  display: flex;
  flex-direction: column;
  gap: var(--spacing-xs);
}

.coordination__facts {
  display: grid;
  grid-template-columns: max-content 1fr;
  gap: var(--spacing-2xs) var(--spacing-md);
  margin: 0;
}

.coordination__actions {
  display: flex;
}

.coordination__records {
  display: flex;
  flex-direction: column;
  gap: var(--spacing-xs);
}

.coordination__record {
  padding: var(--spacing-xs);
  border: 1px solid color-mix(in srgb, currentcolor 25%, transparent);
  border-radius: var(--border-radius);
}

.coordination__record--bad {
  border-color: var(--error-color, #d33);
  border-width: 2px;
}

.coordination__record--warn {
  border-color: var(--warning-color, #e8a317);
}

.coordination__facts dd {
  margin: 0;
}
</style>
