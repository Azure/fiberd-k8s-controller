package v1alpha1

const (
	// LabelGrant labels every object the controller creates for a grant with the grant name.
	LabelGrant = "fiberd.io/grant"

	// LabelGrantUID labels every object the controller creates for a grant with the grant UID.
	LabelGrantUID = "fiberd.io/grant-uid"

	// LabelManagedBy names the tool that manages an object, as the Kubernetes recommended
	// labels define it.
	LabelManagedBy = "app.kubernetes.io/managed-by"

	// ManagedBy is the value every object the controller creates carries under LabelManagedBy.
	ManagedBy = "fiberd-k8s-controller"

	// LabelRuntimePrefix starts the namespace label that adds one runtime as an exception.
	// RuntimeLabel spells the whole key. The admission policy repeats the prefix, and a test
	// keeps the two equal.
	LabelRuntimePrefix = "runtimes.fiberd.io/"

	// LabelRuntimeValue is the only value of that label that adds the exception. The admission
	// policy repeats it, and a test keeps the two equal.
	LabelRuntimeValue = "true"

	// GrantPolicyName is the name of the one GrantPolicy. The CRD rule on GrantPolicy and the
	// fiberd-grants binding repeat it.
	GrantPolicyName = "default"

	// DigestPattern is the form of a zygote digest. The CRD marker on spec.zygote.digest
	// holds the same pattern. It must stay equal to fiberd's core.TemplateDigestPattern, and a
	// test checks it.
	DigestPattern = "^sha256:[a-f0-9]{64}$"

	// repositoryBody is a fully qualified repository with no tag or digest. The host is
	// localhost, a name with a dot, or a name with a port, so a bare name such as
	// library/fiberd never passes for a host, and at least one path component follows, so an
	// entry can never admit a whole registry. The path grammar is the OCI distribution
	// reference's.
	repositoryBody = `(localhost(:[0-9]{1,5})?|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+(:[0-9]{1,5})?|[a-z0-9]([a-z0-9-]*[a-z0-9])?:[0-9]{1,5})(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)+`

	// ImageRepositoryPattern is the form of a GrantPolicy images or helperImages entry. The CRD
	// markers on spec.images and spec.helperImages hold the same pattern, and a test checks it.
	ImageRepositoryPattern = `^` + repositoryBody + `$`

	// RegistryPattern is the form of spec.zygote.registry and of a GrantPolicy registries entry,
	// a repository with an optional http:// scheme, as fiberd's -registry takes it. A bare
	// repository already means TLS, so https:// would only give a repository a second spelling.
	// fiberd appends @<digest>, so a tag or digest never belongs here. The CRD markers hold the
	// same pattern, and a test checks it.
	RegistryPattern = `^(http://)?` + repositoryBody + `$`

	// SealKeySecretKey is the data key of the Secret spec.zygote.sealKeySecretName names. It
	// holds the tenant's 32-byte symmetric seal key as a JWK.
	SealKeySecretKey = "seal-key.json"

	// ConditionProgressing reports whether the grant Pods are being rolled out.
	ConditionProgressing = "Progressing"

	// ConditionReady reports whether the grant has a Pod that serves fibers.
	ConditionReady = "Ready"

	// PodConditionZygoteReady is the Pod condition fiberd sets once its zygote is warm. It must
	// stay equal to the constant of the same name in fiberd's Kubernetes home, and a test checks it.
	PodConditionZygoteReady = "fiberd.io/zygote-ready"

	// ReasonTemplateWarm is the PodConditionZygoteReady reason while the condition is True.
	// fiberd holds a warm zygote template for at least one grant. It must stay equal to the
	// constant of the same name in fiberd's Kubernetes home, and a test checks it.
	ReasonTemplateWarm = "TemplateWarm"

	// ReasonNoWarmTemplate is the PodConditionZygoteReady reason while the condition is False.
	// fiberd holds no warm zygote template yet. It must stay equal to the constant of the same
	// name in fiberd's Kubernetes home, and a test checks it.
	ReasonNoWarmTemplate = "NoWarmTemplate"

	// ReasonPending means the grant's Deployment does not exist yet, or has
	// not yet observed the grant's latest spec.
	ReasonPending = "Pending"

	// ReasonUnavailable means the grant's Deployment exists but has no
	// available Pod.
	ReasonUnavailable = "Unavailable"

	// ReasonAvailable means the grant's Deployment has at least one
	// available Pod.
	ReasonAvailable = "Available"

	// ReasonInvalidSpec means the controller cannot build the grant Pod from
	// the spec. Nothing is applied until the spec changes, so a Deployment
	// built from an earlier spec keeps serving.
	ReasonInvalidSpec = "InvalidSpec"

	// ReasonForbidden means the grant's namespace does not let the
	// controller apply the grant's Deployment or Service. A RoleBinding
	// there grants it.
	ReasonForbidden = "Forbidden"

	// ReasonDeploymentConflict means a Deployment with the grant's object
	// name exists and the grant does not control it. The controller leaves
	// it alone.
	ReasonDeploymentConflict = "DeploymentConflict"

	// ReasonServiceConflict means a Service with the grant's object name
	// exists and the grant does not control it. The controller leaves it
	// alone.
	ReasonServiceConflict = "ServiceConflict"

	// ReasonHomeGrantWritten means the grant of a CapacityGrant with spec.home is in the
	// home's grants Secret. The home may not have admitted it yet.
	ReasonHomeGrantWritten = "HomeGrantWritten"

	// ReasonHomeNotAllowed means the grants Secret that spec.home names does not opt in to
	// the grant. Nothing is written until it does.
	ReasonHomeNotAllowed = "HomeNotAllowed"

	// ReasonHomeNotFound means the grants Secret that spec.home names does not exist.
	ReasonHomeNotFound = "HomeNotFound"

	// ReasonHomeNotWritable means the API server refused the write of the grant into the grants
	// Secret that spec.home names, which is full or immutable.
	ReasonHomeNotWritable = "HomeNotWritable"

	// LabelSharedHome marks a Secret as the grants Secret of a home that serves CapacityGrants
	// with spec.home. Only LabelSharedHomeValue opts in.
	LabelSharedHome = "fiberd.io/shared-home"

	// LabelSharedHomeValue is the only value of LabelSharedHome that opts in.
	LabelSharedHomeValue = "true"

	// AnnotationAllowedNamespaces on a grants Secret lists, comma-separated, the namespaces
	// whose CapacityGrants may write their grant there. * allows every namespace.
	AnnotationAllowedNamespaces = "fiberd.io/allowed-namespaces"

	// AnnotationHomeNodeID on a grants Secret is the node ID of the home that mounts it. A
	// CapacityGrant's spec.home.nodeID must equal it.
	AnnotationHomeNodeID = "fiberd.io/node-id"

	// HomeGrantKeySuffix ends the key of a grant in a grants Secret, which is the
	// CapacityGrant's UID followed by it. fiberd reads only *.jwt files in its grants
	// directory.
	HomeGrantKeySuffix = ".jwt"

	// Finalizer keeps a grant until the controller has cleaned up what it created.
	Finalizer = "fiberd.io/finalizer"
)
