// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// reportMap returns the ConfigMap of a report in the given version.
func reportMap(version, data string) []corev1.ConfigMap {
	return []corev1.ConfigMap{{
		ObjectMeta: metav1.ObjectMeta{Name: "b-1", ResourceVersion: version},
		Data:       map[string]string{reportKey: data},
	}}
}

func TestReportTracker_CountsAReportAfterAChange(t *testing.T) {
	g := NewWithT(t)
	var tracker reportTracker
	var log testLog
	// The time in the report lies in the future. Only the controller's clock counts.
	data := `{"time":"2099-01-01T00:00:00Z","broken":["a-1"]}`

	g.Expect(tracker.observe(testStart, reportMap("1", data), log.logger())).
		To(BeEmpty(), "nobody knows how old the first version is")
	g.Expect(tracker.observe(testStart.Add(10*time.Second), reportMap("1", data), log.logger())).To(BeEmpty())

	changed := testStart.Add(20 * time.Second)
	reports := tracker.observe(changed, reportMap("2", data), log.logger())
	g.Expect(reports).To(HaveKey("b-1"))
	g.Expect(reports["b-1"].Broken).To(Equal([]string{"a-1"}))

	g.Expect(tracker.observe(changed.Add(60*time.Second), reportMap("2", data), log.logger())).To(HaveKey("b-1"))
	g.Expect(tracker.observe(changed.Add(61*time.Second), reportMap("2", data), log.logger())).To(BeEmpty())
	g.Expect(tracker.observe(changed.Add(70*time.Second), reportMap("3", data), log.logger())).To(HaveKey("b-1"))
	g.Expect(log.text()).To(BeEmpty())
}

func TestReportTracker_ForgetsAReportThatIsGone(t *testing.T) {
	g := NewWithT(t)
	var tracker reportTracker
	var log testLog
	tracker.observe(testStart, reportMap("1", `{"broken":[]}`), log.logger())
	tracker.observe(testStart, reportMap("2", `{"broken":[]}`), log.logger())
	g.Expect(tracker.observe(testStart, nil, log.logger())).To(BeEmpty())
	g.Expect(tracker.sightings).To(BeEmpty())
}

func TestReportTracker_IgnoresAndLogsAnInvalidReport(t *testing.T) {
	missing := func(version string) []corev1.ConfigMap {
		cms := reportMap(version, "")
		cms[0].Data = nil
		return cms
	}
	for name, tc := range map[string]struct {
		configMaps func(version string) []corev1.ConfigMap
		want       string
	}{
		"without the key": {missing, "unexpected end of JSON input"},
		"empty value": {
			func(version string) []corev1.ConfigMap { return reportMap(version, "") },
			"unexpected end of JSON input",
		},
		"no JSON": {
			func(version string) []corev1.ConfigMap { return reportMap(version, "broken: []") },
			"invalid character",
		},
		"another type": {
			func(version string) []corev1.ConfigMap { return reportMap(version, `{"broken":"a-1"}`) },
			"cannot unmarshal string",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			var tracker reportTracker
			var log testLog
			for _, version := range []string{"1", "2", "2"} {
				g.Expect(tracker.observe(testStart, tc.configMaps(version), log.logger())).To(BeEmpty())
			}
			g.Expect(log.text()).To(And(ContainSubstring(`"configMap"="b-1"`), ContainSubstring(tc.want)))
			g.Expect(log.lines).To(HaveLen(2), "one line per version")

			g.Expect(tracker.observe(testStart, reportMap("3", `{"broken":[]}`), log.logger())).
				To(HaveKey("b-1"), "a valid version counts again")
		})
	}
}
