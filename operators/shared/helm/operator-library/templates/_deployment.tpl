{{/*
Operator Deployment skeleton shared by the operator charts.

Consuming charts render it with a one-line template that passes the root context:

    {{- include "operator-library.deployment" . }}

All settings (image, replicas, resources, nodeSelector, tolerations,
priorityClassName, webhook, leaderElection, metrics, metrics.tls,
rbac.namespaceScoped, logging, errorTracking, extraArgs, extraEnv,
extraVolumes, extraVolumeMounts) are read from the consuming chart's .Values.
What only the chart knows — an operator-specific flag derived
from its own values, an environment variable — comes through the
"operator-library.chart.args" and "operator-library.chart.env" hooks (see
_helpers.tpl), so the library names no operator.
*/}}
{{- define "operator-library.deployment" -}}
{{- $metricsTLS := include "operator-library.metricsTLS" . }}
{{- $metricsCertDir := "/tmp/k8s-metrics-server/serving-certs" }}
{{- range .Values.extraArgs }}
{{- if regexMatch "^--?metrics-(cert-dir|accept-clear-text)(=|$)" . }}
{{- fail (printf "extraArgs must not contain %q: set metrics.tls.mode and metrics.tls.clearText instead" .) }}
{{- end }}
{{- end }}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ include "operator-library.fullname" . }}
  namespace: {{ .Release.Namespace }}
  labels:
    {{- include "operator-library.labels" . | nindent 4 }}
spec:
  replicas: {{ .Values.replicas }}
  selector:
    matchLabels:
      {{- include "operator-library.selectorLabels" . | nindent 6 }}
  template:
    metadata:
      labels:
        {{- include "operator-library.selectorLabels" . | nindent 8 }}
    spec:
      serviceAccountName: {{ include "operator-library.serviceAccountName" . }}
      {{- with .Values.priorityClassName }}
      priorityClassName: {{ . | quote }}
      {{- end }}
      {{- with .Values.nodeSelector }}
      nodeSelector:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- with .Values.tolerations }}
      tolerations:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        fsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      # Best-effort spread across nodes so a single node drain cannot evict
      # every replica — and with it the in-process admission webhook — at once.
      # ScheduleAnyway keeps single-node (kind) clusters schedulable.
      topologySpreadConstraints:
        - maxSkew: 1
          topologyKey: kubernetes.io/hostname
          whenUnsatisfiable: ScheduleAnyway
          labelSelector:
            matchLabels:
              {{- include "operator-library.selectorLabels" . | nindent 14 }}
      containers:
        - name: manager
          image: "{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}{{ with .Values.image.digest }}@{{ . }}{{ end }}"
          imagePullPolicy: {{ .Values.image.pullPolicy }}
          {{- $errorTrackingEnv := include "operator-library.errorTrackingEnv" . | trim }}
          args:
            {{- if and .Values.leaderElection.enabled (not .Values.webhook.standalone) }}
            - --leader-elect
            {{- end }}
            {{- if .Values.rbac.namespaceScoped }}
            - --namespace={{ .Release.Namespace }}
            # Target clusters off: a namespace-scoped install renders a Role in
            # the release namespace and nothing anywhere else, so the operator
            # may not read the registration Secrets in the clusters namespace.
            # Left at its default the Secret informer would be widened to a
            # namespace the operator has no grant for, the cache would never
            # sync, and the manager would fail to start.
            - --clusters-namespace=
            {{- end }}
            {{- if .Values.webhook.standalone }}
            # Standalone admission webhook: this release reconciles nothing and
            # holds no lease, so the manager serves the webhooks only and its
            # ClusterRole carries no leases grant.
            - --enable-controllers=false
            {{- end }}
            {{- if not .Values.webhook.enabled }}
            - --enable-webhooks=false
            {{- end }}
            {{- with .Values.controller }}
            {{- with .maxConcurrentReconciles }}
            - --max-concurrent-reconciles={{ . }}
            {{- end }}
            {{- with .defaultImagePullPolicy }}
            - --default-image-pull-policy={{ . }}
            {{- end }}
            {{- end }}
            {{- with include "operator-library.chart.args" . }}
            {{- . | trim | nindent 12 }}
            {{- end }}
            - --metrics-bind-address=:{{ .Values.metrics.port }}
            {{- if ne $metricsTLS "disabled" }}
            - --metrics-cert-dir={{ $metricsCertDir }}
            {{- if ne $metricsTLS "Refuse" }}
            - --metrics-accept-clear-text
            {{- end }}
            {{- end }}
            - --health-probe-bind-address=:8081
            {{- if .Values.logging.development }}
            - --zap-devel=true
            {{- end }}
            {{- with .Values.logging.level }}
            - --zap-log-level={{ . }}
            {{- end }}
            {{- with .Values.logging.encoder }}
            - --zap-encoder={{ . }}
            {{- end }}
            {{- /* An operator image older than the flag exits on it, so it is
                 rendered only when error tracking is on. */}}
            {{- if $errorTrackingEnv }}
            {{- with .Values.errorTracking.reportAfter }}
            - --error-tracking-report-after={{ . }}
            {{- end }}
            {{- end }}
            {{- with .Values.extraArgs }}
            {{- toYaml . | nindent 12 }}
            {{- end }}
          {{- $chartEnv := include "operator-library.chart.env" . | trim }}
          {{- if or $chartEnv $errorTrackingEnv .Values.extraEnv }}
          env:
            {{- with $chartEnv }}
            {{- . | nindent 12 }}
            {{- end }}
            {{- with $errorTrackingEnv }}
            {{- . | nindent 12 }}
            {{- end }}
            {{- with .Values.extraEnv }}
            {{- toYaml . | nindent 12 }}
            {{- end }}
          {{- end }}
          ports:
            - name: metrics
              containerPort: {{ .Values.metrics.port }}
              protocol: TCP
            - name: health
              containerPort: 8081
              protocol: TCP
            {{- if .Values.webhook.enabled }}
            - name: webhook
              containerPort: 9443
              protocol: TCP
            {{- end }}
          livenessProbe:
            httpGet:
              path: /healthz
              port: 8081
          readinessProbe:
            httpGet:
              path: /readyz
              port: 8081
          resources:
            {{- toYaml .Values.resources | nindent 12 }}
          {{- if or .Values.webhook.enabled (ne $metricsTLS "disabled") .Values.extraVolumeMounts }}
          volumeMounts:
            {{- if .Values.webhook.enabled }}
            - name: webhook-certs
              mountPath: /tmp/k8s-webhook-server/serving-certs
              readOnly: true
            {{- end }}
            {{- if ne $metricsTLS "disabled" }}
            - name: metrics-certs
              mountPath: {{ $metricsCertDir }}
              readOnly: true
            {{- end }}
            {{- with .Values.extraVolumeMounts }}
            {{- toYaml . | nindent 12 }}
            {{- end }}
          {{- end }}
          securityContext:
            allowPrivilegeEscalation: false
            capabilities:
              drop:
                - ALL
            readOnlyRootFilesystem: true
            seccompProfile:
              type: RuntimeDefault
      {{- if or .Values.webhook.enabled (ne $metricsTLS "disabled") .Values.extraVolumes }}
      volumes:
        {{- if .Values.webhook.enabled }}
        - name: webhook-certs
          secret:
            secretName: {{ include "operator-library.fullname" . }}-webhook-cert
        {{- end }}
        {{- if ne $metricsTLS "disabled" }}
        - name: metrics-certs
          secret:
            secretName: {{ include "operator-library.fullname" . }}-metrics-cert
        {{- end }}
        {{- with .Values.extraVolumes }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
      {{- end }}
{{- end }}

{{/*
Environment variables that switch on error tracking in the manager: nothing
unless errorTracking.dsnSecretRef.name is set. The block can be missing: helm
upgrade --reuse-values keeps the values of an older chart version.
*/}}
{{- define "operator-library.errorTrackingEnv" -}}
{{- with .Values.errorTracking }}
{{- $environment := .environment }}
{{- with .dsnSecretRef }}
{{- if .name }}
- name: SENTRY_DSN
  valueFrom:
    secretKeyRef:
      name: {{ .name | quote }}
      key: {{ .key | default "dsn" | quote }}
- name: SENTRY_RELEASE
  value: {{ printf "%s@%s" $.Chart.Name ($.Values.image.tag | default $.Chart.AppVersion) | quote }}
{{- with $environment }}
{{- /* The kubelet replaces $(NAME) in a value with the variable NAME, also with
     one a Secret fills. "$$" is its escape for "$". */}}
- name: SENTRY_ENVIRONMENT
  value: {{ . | replace "$" "$$" | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
