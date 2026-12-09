// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"slices"
	"time"

	"github.com/wmnsk/go-pfcp/ie"
)

// urrUsage is what this UPF has measured for a URR, and when.
type urrUsage struct {
	// since is when the measurement the next report covers began: the URR's creation or
	// its last report. It is the report's Start Time.
	since time.Time

	// unreported is the volume measured since the last report. toThreshold is the volume
	// measured since the Volume Threshold was last applied: a threshold report re-applies
	// every threshold, a report for another trigger none (TS 29.244 clause 5.2.2.3.1).
	unreported  volumeCounts
	toThreshold volumeCounts

	// meteredTo is the instant up to which time has been metered into metered and
	// toTimeThreshold. Time is metered from the first traffic this UPF sees for the URR
	// (clause 5.2.2.2.1), to within a poll, and only while the URR measures duration:
	// meteredTo is zero before that traffic, and from when duration measurement is
	// turned off until the first traffic after it is turned on again.
	meteredTo time.Time
	// metered is the time metered since the last report. toTimeThreshold is the time
	// metered since the Time Threshold was last applied.
	metered         time.Duration
	toTimeThreshold time.Duration
	// durationCarry is the part of a second the last report's Duration Measurement, which
	// counts whole seconds, could not carry.
	durationCarry time.Duration

	// volumeThresholdSent and timeThresholdSent say the control plane sent that threshold
	// since the last report. If that report is refused, the threshold is counted from the
	// report before it, the last the control plane counted, rather than restored to what
	// the refused report re-applied.
	volumeThresholdSent bool
	timeThresholdSent   bool

	// nextPeriod is when the measurement period next ends. Zero until the URR has a
	// period.
	nextPeriod time.Time

	// toQuota is the volume counted against the Volume Quota: since it was granted,
	// together with what was measured since the last report before that (clause
	// 5.2.2.3.1 NOTE 1). Reports do not reset it.
	toQuota volumeCounts
	// quotaExhausted holds once the quota is reached, until a Volume Quota IE grants a new
	// one. quotaReportDue says a VOLQU report of it is yet to be generated.
	// quotaAwaitingUsage says a quota of zero was exhausted with VOLQU set and no usage to
	// report: the first usage credited after it is reported. Turning VOLQU off clears both
	// at once, and turning it on again does not set them.
	quotaExhausted     bool
	quotaReportDue     bool
	quotaAwaitingUsage bool
	// quotaSent says a Volume Quota was granted since the last report: like a threshold
	// sent then, it is counted from the report before it if that report is refused.
	quotaSent bool

	// nextSeq is the UR-SEQN of the next report: 0 for the first, then one more for each
	// (clause 5.2.2.3.1).
	nextSeq uint32

	// outstanding is a report that has not been delivered, and inFlight says whether it is
	// being sent. Until it is delivered the URR starts no other report: its usage
	// accumulates for the next one. An outstanding report that did not reach the control
	// plane is sent again as it was, with its UR-SEQN, so that a control plane that did
	// receive it, and lost only its answer, counts it once.
	outstanding *usageReport
	inFlight    bool
	// outstandingReset says the URR was reset, on losing its last PDR, while its
	// outstanding report was held. Its thresholds count afresh from the reset, so a
	// refusal gives back to them only the usage that report carried.
	outstandingReset bool
	// outstandingReplayed says the outstanding report went out again in a Session
	// Modification Response, ahead of a termination report. The control plane may have
	// counted that copy, which it cannot refuse, so a later refusal of the report is not
	// taken as not counted.
	outstandingReplayed bool
}

// CreateURR adds a URR to the session. A Create URR naming a URR the session already
// holds replaces its provisioning and keeps what was measured for it, so that a control
// plane that repeats a modification whose response it lost neither loses the URR's usage
// nor has it reported twice. A changed period starts afresh, as Update URR has it.
func (s *PFCPSession) CreateURR(u urr, now time.Time) {
	for i := range s.urrs {
		if held := s.urrs[i]; held.urrID == u.urrID {
			u.usage = held.usage
			u.usage.setMeteringDuration(held.measureDuration, u.measureDuration, now)

			if u.measurementPeriod != held.measurementPeriod || (u.triggers.periodic && !held.triggers.periodic) {
				u.usage.nextPeriod = time.Time{}
			}

			u.applyNewLimits(u.volumeThreshold.isSet(), u.timeThreshold > 0, u.volumeQuota.isSet())

			s.urrs[i] = u

			return
		}
	}

	u.usage = urrUsage{since: now}
	u.checkQuota()
	s.urrs = append(s.urrs, u)
}

// UpdateURR changes the IEs an Update URR carried and keeps the rest (clause 7.5.4.4). An
// update of a URR the session does not hold is a ruleNotFound.
func (s *PFCPSession) UpdateURR(u urr, has urrIEs, now time.Time) error {
	held := s.findURR(u.urrID)
	if held == nil {
		return &ruleNotFound{ruleType: ie.RuleIDTypeURR, ruleID: u.urrID}
	}

	if has.measurementMethod {
		held.usage.setMeteringDuration(held.measureDuration, u.measureDuration, now)
		held.measureVolume = u.measureVolume
		held.measureDuration = u.measureDuration
	}

	if has.reportingTriggers {
		// A period turned on again starts afresh, not from where it was turned off.
		if u.triggers.periodic && !held.triggers.periodic {
			held.usage.nextPeriod = time.Time{}
		}

		held.triggers = u.triggers
		held.dropQuotaReportWithoutVOLQU()
	}

	if has.measurementPeriod {
		held.measurementPeriod = u.measurementPeriod
		// The new period runs from the next poll.
		held.usage.nextPeriod = time.Time{}
	}

	if has.volumeThreshold {
		held.volumeThreshold = u.volumeThreshold
	}

	if has.timeThreshold {
		held.timeThreshold = u.timeThreshold
	}

	if has.volumeQuota {
		held.volumeQuota = u.volumeQuota
	}

	held.applyNewLimits(has.volumeThreshold, has.timeThreshold, has.volumeQuota)

	return nil
}

// RemoveURR removes the URR and returns it as it was. A removal of a URR the session does
// not hold is a ruleNotFound.
func (s *PFCPSession) RemoveURR(id uint32) (urr, error) {
	for i, u := range s.urrs {
		if u.urrID == id {
			s.urrs = append(s.urrs[:i], s.urrs[i+1:]...)
			return u, nil
		}
	}

	return urr{}, &ruleNotFound{ruleType: ie.RuleIDTypeURR, ruleID: id}
}

func (s *PFCPSession) findURR(id uint32) *urr {
	for i := range s.urrs {
		if s.urrs[i].urrID == id {
			return &s.urrs[i]
		}
	}

	return nil
}

// addUsage credits the volume the datapath counted for a PDR to the URRs that measure it.
func (s *PFCPSession) addUsage(pdrID uint32, v volumeCounts, at time.Time) {
	p, ok := s.findPDR(pdrID)
	if !ok {
		return
	}

	for _, id := range p.urrIDList {
		if u := s.findURR(id); u != nil {
			u.addVolume(v, at)
		}
	}
}

func (u *urr) addVolume(v volumeCounts, at time.Time) {
	if v.isZero() {
		return
	}

	if u.measureDuration && u.usage.meteredTo.IsZero() {
		u.usage.meteredTo = at
	}

	if u.measureVolume {
		u.usage.unreported.add(v)
		u.usage.toThreshold.add(v)
		u.usage.toQuota.add(v)
	}
}

// meter meters the time up to now, if time is being metered. Polls and modifications take
// their time under the association's session lock, so now is never before meteredTo.
func (us *urrUsage) meter(now time.Time) {
	if us.meteredTo.IsZero() {
		return
	}

	d := now.Sub(us.meteredTo)
	us.metered += d
	us.toTimeThreshold += d
	us.meteredTo = now
}

// setMeteringDuration follows a change of the URR's measurement method. Time metered
// before duration measurement is turned off is kept for the next report that measures
// duration; the time it is off is not metered.
func (us *urrUsage) setMeteringDuration(was, is bool, now time.Time) {
	if was && !is {
		us.stopMetering(now)
	}
}

// stopMetering meters the time up to now and stops. Metering starts again at the next
// traffic credited to the URR while it measures duration.
func (us *urrUsage) stopMetering(now time.Time) {
	us.meter(now)
	us.meteredTo = time.Time{}
}

// measures says whether a PDR of the session measures URR id.
func (s *PFCPSession) measures(id uint32) bool {
	return measuredBy(s.pdrs, id)
}

// measuredBy says whether one of pdrs measures URR id.
func measuredBy(pdrs []pdr, id uint32) bool {
	for _, p := range pdrs {
		for _, u := range p.urrIDList {
			if u == id {
				return true
			}
		}
	}

	return false
}

// reportDissociated returns the termination reports of the URRs a modification left
// without a PDR: each URR one of the PDRs the session had before measured, and none of
// its PDRs measures now. Such a URR is kept, and its measurement is stopped and reset; it
// reports what it measured since its last report if that is not null (TS 29.244 clauses
// 5.2.2.3.1 and 8.2.41). A report it has outstanding goes ahead of that one, with its
// UR-SEQN, so that the control plane sees them in order. It stays outstanding, to be sent
// again until the control plane answers it, and a refusal of it gives nothing back: the
// control plane may have counted the copy in the response.
func (s *PFCPSession) reportDissociated(before []pdr, now time.Time) []usageReport {
	var reports []usageReport

	for i := range s.urrs {
		u := &s.urrs[i]
		if !measuredBy(before, u.urrID) || s.measures(u.urrID) {
			continue
		}

		u.usage.stopMetering(now)

		if u.hasMeasurement() {
			if r := u.usage.outstanding; r != nil {
				reports = append(reports, *r)
				u.usage.outstandingReplayed = true
			}

			reports = append(reports, u.report(triggerTERMR, now))
		}

		u.usage.reset(now)
		u.checkQuota() // a quota of zero is exhausted again, as on arrival
	}

	return reports
}

// hasMeasurement says whether the URR's next report would carry a measurement that is
// not null: volume, or at least a whole second, of a measurement that is on.
func (u *urr) hasMeasurement() bool {
	us := &u.usage

	return u.measureVolume && !us.unreported.isZero() ||
		u.measureDuration && us.metered+us.durationCarry >= time.Second
}

// reset discards what the URR measured. Clause 5.2.2.3.1 has the UP function "reset any
// measurement for the URR" when its last PDR is removed; this includes the counts toward
// its thresholds and usage kept while a measurement is off. Its quota counts afresh too:
// the UP function "will not remember any remaining quota" (NOTE 5). Its UR-SEQN, period
// and outstanding report run on.
func (us *urrUsage) reset(now time.Time) {
	us.since = now
	us.unreported, us.toThreshold, us.toQuota = volumeCounts{}, volumeCounts{}, volumeCounts{}
	us.metered, us.toTimeThreshold, us.durationCarry = 0, 0, 0
	us.volumeThresholdSent, us.timeThresholdSent, us.quotaSent = false, false, false
	us.quotaExhausted, us.quotaReportDue, us.quotaAwaitingUsage = false, false, false
	us.outstandingReset = us.outstanding != nil
}

// applyNewLimits applies a Volume or Time Threshold or a Volume Quota the control plane
// has just sent. Each is new whatever its value: a fixed-size grant repeats the last one.
// Each is counted from the URR's last report, so the traffic and time since then are
// deducted from it (clause 5.2.2.3.1 NOTE 1), and forwarding stopped by the old quota
// resumes. A URR left with no quota at all has none to be exhausted.
func (u *urr) applyNewLimits(volumeThreshold, timeThreshold, quota bool) {
	us := &u.usage

	if volumeThreshold {
		us.toThreshold = us.unreported
		us.volumeThresholdSent = true
	}

	if timeThreshold {
		us.toTimeThreshold = us.metered
		us.timeThresholdSent = true
	}

	if quota || !u.volumeQuota.isSet() {
		us.toQuota = us.unreported
		us.quotaExhausted, us.quotaReportDue, us.quotaAwaitingUsage = false, false, false
		us.quotaSent = quota
	}

	u.checkQuota()
}

// hasVolumeToReport says whether the URR's next report would carry volume. Volume is the
// usage a Volume Quota counts. Time is not: metering runs on without traffic, so a quota of
// zero reported for time alone would answer a control plane that stops a rating group, and
// it could stop it again with another zero quota.
func (u *urr) hasVolumeToReport() bool {
	return u.measureVolume && !u.usage.unreported.isZero()
}

// checkQuota records an exhausted Volume Quota. A quota of zero is exhausted on arrival;
// it is reported only if there is volume to report (clause 5.2.2.3.1), so a control plane
// that stops a rating group with one is not answered with a report. Usage the datapath
// counted before the quota arrived may be credited only at a later poll, since an Update
// URR does not read the counts: it is reported then, once. So is volume held while VOLUM
// was off, once VOLUM is on again.
func (u *urr) checkQuota() {
	us := &u.usage

	if us.quotaExhausted {
		// A quota of zero waits for volume to report, and goes back to waiting if VOLUM is
		// turned off again before its report is generated. A reached quota is reported
		// whatever the report carries.
		switch {
		case us.quotaAwaitingUsage && u.hasVolumeToReport():
			us.quotaAwaitingUsage, us.quotaReportDue = false, true
		case us.quotaReportDue && !u.hasVolumeToReport() && !u.volumeQuota.reachedBy(us.toQuota):
			us.quotaAwaitingUsage, us.quotaReportDue = true, false
		}

		return
	}

	if !u.volumeQuota.isSet() {
		return
	}

	reached := u.volumeQuota.reachedBy(us.toQuota)
	if !reached && !u.volumeQuota.hasZero() {
		return
	}

	us.quotaExhausted = true
	awaiting := !reached && !u.hasVolumeToReport()
	us.quotaAwaitingUsage = u.triggers.volumeQuota && awaiting
	us.quotaReportDue = u.triggers.volumeQuota && !awaiting
}

// dropQuotaReportWithoutVOLQU drops the VOLQU report of a URR whose Reporting Triggers no
// longer set VOLQU, due or waiting for usage, when the triggers change rather than at the
// next poll: VOLQU set again before that poll does not bring the report back.
func (u *urr) dropQuotaReportWithoutVOLQU() {
	if !u.triggers.volumeQuota {
		u.usage.quotaReportDue, u.usage.quotaAwaitingUsage = false, false
	}
}

// dueReports returns the reports the session's URRs are to send now: each outstanding
// report not being sent, and a new report from each URR whose triggers have fired. It
// marks every report it returns as being sent.
func (s *PFCPSession) dueReports(now time.Time) []*usageReport {
	var reports []*usageReport

	for i := range s.urrs {
		u := &s.urrs[i]

		// Whether or not a report is outstanding: the quota stops the traffic, whatever
		// becomes of the report that says so.
		u.checkQuota()

		if r := u.usage.outstanding; r != nil {
			u.startPeriod(now)

			if !u.usage.inFlight {
				u.usage.inFlight = true
				reports = append(reports, r)
			}

			continue
		}

		t := u.due(now)

		// A URR no PDR measures is credited no traffic. What it holds -- usage a refused
		// report gave back after its last PDR left -- is kept for its next report, and does
		// not fire a threshold or report an exhausted quota: that would report the usage as
		// though it had just been measured. A VOLQU report stays due, and goes once a PDR
		// measures the URR again.
		if t&(triggerVOLTH|triggerTIMTH|triggerVOLQU) != 0 && !s.measures(u.urrID) {
			t &^= triggerVOLTH | triggerTIMTH | triggerVOLQU
		}

		if t != 0 {
			r := u.report(t, now)
			u.usage.outstanding, u.usage.inFlight = &r, true
			u.usage.outstandingReset, u.usage.outstandingReplayed = false, false
			reports = append(reports, &r)
		}
	}

	return reports
}

// due returns the triggers that have fired for the URR by now.
func (u *urr) due(now time.Time) reportTrigger {
	var t reportTrigger

	us := &u.usage
	us.meter(now)

	if us.quotaReportDue {
		t |= triggerVOLQU
	}

	// A threshold fires only while its measurement is on, so that its report carries it.
	if u.triggers.volumeThreshold && u.measureVolume && u.volumeThreshold.reachedBy(us.toThreshold) {
		t |= triggerVOLTH
	}

	if u.triggers.timeThreshold && u.measureDuration && u.timeThreshold > 0 &&
		us.toTimeThreshold >= u.timeThreshold {
		t |= triggerTIMTH
	}

	u.startPeriod(now)

	if u.triggers.periodic && u.measurementPeriod > 0 && !now.Before(us.nextPeriod) {
		t |= triggerPERIO

		// One report for the periods a stalled poll let pass, not one for each, and the
		// next period where the schedule puts it.
		missed := now.Sub(us.nextPeriod) / u.measurementPeriod
		us.nextPeriod = us.nextPeriod.Add((missed + 1) * u.measurementPeriod)
	}

	return t
}

// startPeriod starts the URR's periodic reporting, if it is on and not yet running: at the
// first poll after the provisioning that set or changed its period, whether or not a
// report is outstanding then.
func (u *urr) startPeriod(now time.Time) {
	if u.triggers.periodic && u.measurementPeriod > 0 && u.usage.nextPeriod.IsZero() {
		u.usage.nextPeriod = now.Add(u.measurementPeriod)
	}
}

// report generates the URR's next usage report and resets the measurement it reports
// (clause 5.2.2.3.1).
//
// A measurement that is off is not reported, and what it measured while it was on is kept
// for the next report once it is on again.
func (u *urr) report(t reportTrigger, now time.Time) usageReport {
	us := &u.usage
	us.meter(now)

	r := usageReport{
		urrID:         u.urrID,
		seq:           us.nextSeq,
		trigger:       t,
		start:         us.since,
		end:           now,
		durationCarry: us.durationCarry,
	}

	us.nextSeq++

	if u.measureVolume {
		r.hasVolume, r.volume = true, us.unreported
		us.unreported = volumeCounts{}
	}

	if u.measureDuration {
		d := us.metered + us.durationCarry
		r.hasDuration, r.metered, r.duration = true, us.metered, d.Truncate(time.Second)
		us.metered, us.durationCarry = 0, d-r.duration
	}

	us.since = now
	us.volumeThresholdSent, us.timeThresholdSent, us.quotaSent = false, false, false

	// A threshold report re-applies all of the URR's thresholds; a report for another
	// trigger leaves them counting on (clause 5.2.2.3.1).
	if t&(triggerVOLTH|triggerTIMTH) != 0 {
		r.reapplied = &thresholdState{us.toThreshold, us.toTimeThreshold}
		us.toThreshold, us.toTimeThreshold = volumeCounts{}, 0
	}

	if t&triggerVOLQU != 0 {
		us.quotaReportDue = false
	}

	return r
}

// applyQuotaGates closes the gates of the QERs that stop the traffic of a URR whose quota
// is exhausted, and opens the rest, and returns the QERs whose gate changed, or whose
// last write the datapath did not confirm, as the session now holds them. BESS looks a
// PDR's traffic up at one application QER, the first in its QER ID list, and passes it
// on to the session QER, which carries every rating group, so that application QER is
// the one closed. A PDR whose first QER the session holds only as its session QER is
// stopped there, and the session's other rating groups with it: the QER can still have
// the application entry it had before it was marked, which the PDR would pass. A PDR
// whose first QER the session does not hold is left as it is: its application lookup
// misses, and both pipelines sink that lookup's default gate.
func (s *PFCPSession) applyQuotaGates() []qer {
	closed := map[QosLevel]map[uint32]bool{ApplicationQos: {}, SessionQos: {}}

	for _, p := range s.pdrs {
		if !s.anyQuotaExhausted(p.urrIDList) {
			continue
		}

		// A PDR without a QER is looked up as QER 0, which a session can hold.
		id, level := firstQERID(p), SessionQos
		if slices.ContainsFunc(s.qers, func(q qer) bool {
			return q.qerID == id && q.qosLevel == ApplicationQos
		}) {
			level = ApplicationQos
		}

		closed[level][id] = true
	}

	var changed []qer

	for i := range s.qers {
		q := &s.qers[i]

		if want := closed[q.qosLevel][q.qerID]; q.quotaClosed != want || q.quotaGateUnconfirmed {
			q.quotaClosed = want
			q.quotaGateUnconfirmed = false
			changed = append(changed, *q)
		}
	}

	return changed
}

// markQuotaGatesUnconfirmed marks every QER on the datapath entry of one of gates as one
// whose gate the datapath did not confirm, so the next applyQuotaGates writes it again.
func (s *PFCPSession) markQuotaGatesUnconfirmed(gates []qer) {
	for _, g := range gates {
		for i := range s.qers {
			if s.qers[i].sharesEntryWith(g) {
				s.qers[i].quotaGateUnconfirmed = true
			}
		}
	}
}

// withQERs adds to a modification's QER writes the QERs it changed without naming them:
// those whose quota gate changed, and those the session QER marking moved. They do not go
// through heldVersions, which picks the first QER of an updated ID, as an Update QER does:
// two QERs of one ID can sit at different levels, which are different datapath entries,
// and the first can be the session QER while the change is at the application QER. A QER
// is left out only when the writes already hold one on its entry, so each entry is
// written once.
func withQERs(writes, extra []qer) []qer {
	for _, e := range extra {
		if !slices.ContainsFunc(writes, e.sharesEntryWith) {
			writes = append(writes, e)
		}
	}

	return writes
}

// withPDRs adds to a modification's PDR writes the PDRs the session QER marking changed
// the first QER of, unless the writes already hold one of its ID on its entry.
func withPDRs(writes, extra []pdr) []pdr {
	for _, e := range extra {
		if !slices.ContainsFunc(writes, func(w pdr) bool {
			return w.pdrID == e.pdrID && w.occupiesSameEntryAs(e)
		}) {
			writes = append(writes, e)
		}
	}

	return writes
}

func (s *PFCPSession) anyQuotaExhausted(urrIDs []uint32) bool {
	for _, id := range urrIDs {
		if u := s.findURR(id); u != nil && u.usage.quotaExhausted {
			return true
		}
	}

	return false
}

// reportOutcome is what became of a report that was sent.
type reportOutcome int

const (
	// reportDelivered: the control plane accepted it.
	reportDelivered reportOutcome = iota
	// reportRejected: the control plane answered and refused it, so it counted none of it,
	// unless a Session Modification Response also carried it.
	reportRejected
	// reportUndelivered: no answer, or the report could not be sent. The control plane
	// may have counted it.
	reportUndelivered
)

// settleReports records what became of reports the session's URRs sent. A report that is
// no longer the URR's outstanding one -- the URR was removed, or replaced by a new URR of
// the same ID, or the report settled already -- is left alone. Reports are matched by
// identity: a URR re-created under the same ID numbers its reports from 0 again.
func (s *PFCPSession) settleReports(sent []*usageReport, outcome reportOutcome) {
	for _, r := range sent {
		u := s.findURR(r.urrID)
		if u == nil || u.usage.outstanding != r {
			continue
		}

		us := &u.usage

		// A refusal of a report the control plane also had in a response is not taken as
		// not counted: giving its usage back would bill it again, under a new UR-SEQN.
		o := outcome
		if o == reportRejected && us.outstandingReplayed {
			o = reportDelivered
		}

		switch o {
		case reportDelivered:
			us.outstanding, us.inFlight = nil, false
		case reportRejected:
			// Refused, so not counted: the next report carries its usage instead, from its
			// Start Time, with the carry it took. A threshold report had re-applied the
			// thresholds; they count on from where they were. A threshold sent since the
			// report is counted from the report before it (clause 5.2.2.3.1 NOTE 1).
			//
			// After a reset only the report's own usage goes back, the thresholds counting
			// afresh, and of its time only the whole seconds it reported: the part of a
			// second it left was dropped with the reset, as it is when the report is
			// delivered.
			us.unreported.add(r.volume)
			us.since = r.start

			p := r.reapplied
			if us.outstandingReset {
				us.metered += r.duration
				p = &thresholdState{r.volume, r.duration}
			} else {
				us.metered += r.metered
				us.durationCarry = r.durationCarry
			}

			switch {
			case us.volumeThresholdSent:
				us.toThreshold = us.unreported
			case p != nil:
				us.toThreshold.add(p.toThreshold)
			}

			switch {
			case us.timeThresholdSent:
				us.toTimeThreshold = us.metered
			case p != nil:
				us.toTimeThreshold += p.toTimeThreshold
			}

			if us.quotaSent {
				us.toQuota = us.unreported
			}

			// The quota is still exhausted and its traffic stopped, so nothing else may
			// ever trigger a report: the VOLQU report is due again, if VOLQU is still set.
			if r.trigger&triggerVOLQU != 0 && us.quotaExhausted && u.triggers.volumeQuota {
				us.quotaReportDue = true
			}

			us.outstanding, us.inFlight = nil, false
		case reportUndelivered:
			us.inFlight = false
		}
	}
}

// finalReports are the reports of a URR leaving its session: its outstanding report, if
// it has one, and a termination report of what it measured since (TS 29.244 clauses
// 5.2.2.3.1 and 8.2.41). The outstanding one may have reached the control plane already;
// it is sent again with its UR-SEQN, so it is counted once.
func (u *urr) finalReports(now time.Time) []usageReport {
	var reports []usageReport

	if r := u.usage.outstanding; r != nil {
		reports = append(reports, *r)
	}

	return append(reports, u.report(triggerTERMR, now))
}
