package controller

// SOK management access to NATS JetStream (NACK) resources for future messaging
// controllers. The Helm chart creates NACK's own runtime ClusterRole separately.
// The rules below apply to the SOK ServiceAccount. Kustomize grants them
// unconditionally, as for PostgreSQL. Helm grants them only when
// messaging.nackResourceAccess.enabled is true.
//
//+kubebuilder:rbac:groups=jetstream.nats.io,resources=accounts;streams;consumers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=jetstream.nats.io,resources=accounts/status;streams/status;consumers/status,verbs=get
