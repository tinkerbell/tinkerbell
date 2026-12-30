package bmc

import (
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	"k8s.io/apimachinery/pkg/conversion"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
)

// v1alpha2 has no Machine kind: a Hardware holds the connection to its own BMC, in spec.bmc. The
// conversions in this file move a deprecated bmc Machine there, and give the connection a
// deprecated bmc Task carries its v1alpha2 form. They convert one way only, so the types are tagged
// +k8s:conversion-gen=false and conversion-gen generates nothing for them; it finds the functions
// below by their names and registers them with the scheme.
//
// A caller that holds a Machine or a Task calls the function of that kind, which knows the
// namespace of the connection: there is no other way into these conversions from outside the API.

// Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC converts a bmc Machine to the spec.bmc of the
// v1alpha2 Hardware it is the BMC of. It is the custom conversion that moves a Machine into a Hardware:
// the two types are not versions of one another, so nothing pairs them but this function.
//
// A Machine is its connection (see Convert_v1alpha1_Connection_To_v1alpha2_Connection), in the
// Machine's namespace. The function sets out's connection and leaves the fields a Machine has nothing
// for (jobs, serialConsole, virtualMediaDevice) as they are, so it converts into the spec.bmc a
// Hardware already has. The Machine's status, the power state Rufio last read, is not converted:
// v1alpha2 reports it in the conditions of the Hardware.
//
// The result shares no memory with in.
func Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC(in *Machine, out *v1alpha2.HardwareBMC, s conversion.Scope) error {
	return Convert_v1alpha1_Connection_To_v1alpha2_Connection(&in.Spec.Connection, &out.Connection, convert.WithNamespace(s, in.Namespace))
}

// Convert_v1alpha1_Task_To_v1alpha2_Connection converts a bmc Task to the v1alpha2 form of the
// connection it runs its action against (see Convert_v1alpha1_Connection_To_v1alpha2_Connection), in
// the Task's namespace. v1alpha2 has no Task kind of this group, and a Job runs the action: that is
// Rufio's translation, not a conversion. The result shares no memory with in.
func Convert_v1alpha1_Task_To_v1alpha2_Connection(in *Task, out *bmcv2.Connection, s conversion.Scope) error {
	return Convert_v1alpha1_Connection_To_v1alpha2_Connection(&in.Spec.Connection, out, convert.WithNamespace(s, in.Namespace))
}

// Convert_v1alpha1_Connection_To_v1alpha2_Connection converts the connection of a bmc Machine or Task
// to the v1alpha2 form used in Hardware.spec.bmc and Jobs.
//
// v1alpha2 differs in more than names. The Secret references (credentials, and the RPC provider's HMAC
// secrets) are in the namespace of the object that holds the connection, so only their names are kept,
// and a Secret in another namespace returns a NotConvertibleError instead of being pointed at a Secret
// of the same name here. That namespace comes from the scope (convert.WithNamespace); without it a
// reference that names a namespace is not convertible. insecureTLS true is tls.verificationDisabled
// true, and false is no tls. The provider order is providerSelection (see
// Convert_v1alpha1_ProviderOptions_To_v1alpha2_ProviderSelection). The top-level port is dropped, and
// never becomes a provider's port: Rufio and SecondStar never read it (only providerOptions.*.port), so
// moving it into a provider would change which port is dialled (a Redfish-only Machine with the
// defaulted 623 would be dialled on 623). The bmc Machine keeps it. A provider name v1alpha2 does not
// know, or a value it cannot hold, returns a NotConvertibleError.
func Convert_v1alpha1_Connection_To_v1alpha2_Connection(in *Connection, out *bmcv2.Connection, s conversion.Scope) error {
	*out = bmcv2.Connection{Host: in.Host}
	if in.InsecureTLS {
		out.TLS = &bmcv2.TLS{VerificationDisabled: convert.Ptr(true)}
	}
	if name := in.AuthSecretRef.Name; name != "" {
		if err := sameNamespace(s, "credentials Secret", in.AuthSecretRef.Namespace, name); err != nil {
			return err
		}
		out.CredentialsSecretRef = &bmcv2.CredentialsSecretReference{Name: name}
	}
	if in.ProviderOptions == nil {
		return nil
	}
	options := &bmcv2.ProviderOptions{}
	if err := Convert_v1alpha1_ProviderOptions_To_v1alpha2_ProviderOptions(in.ProviderOptions, options, s); err != nil {
		return err
	}
	if !reflect.DeepEqual(options, &bmcv2.ProviderOptions{}) {
		out.ProviderOptions = options
	}
	selection := &bmcv2.ProviderSelection{}
	if err := Convert_v1alpha1_ProviderOptions_To_v1alpha2_ProviderSelection(in.ProviderOptions, selection, s); err != nil {
		return err
	}
	if len(selection.Providers) > 0 {
		out.ProviderSelection = selection
	}
	return nil
}

// sameNamespace checks that a Secret a v1alpha1 connection refers to is where v1alpha2 looks for it:
// in the namespace of the object that holds the connection, which the scope holds.
func sameNamespace(s conversion.Scope, what, ns, name string) error {
	if ns == "" {
		return nil
	}
	want, known := convert.Namespace(s)
	if !known {
		return convert.NotConvertible("%s %s/%s names a namespace, and the namespace of the object that holds the connection is not known", what, ns, name)
	}
	if ns != want {
		return convert.NotConvertible("%s %s/%s is not in the namespace of the object that holds the connection (%s)", what, ns, name, want)
	}
	return nil
}

// Convert_v1alpha1_ProviderOptions_To_v1alpha2_ProviderOptions converts the options of each provider.
// The provider order and the provider limit are not options in v1alpha2: see
// Convert_v1alpha1_ProviderOptions_To_v1alpha2_ProviderSelection.
func Convert_v1alpha1_ProviderOptions_To_v1alpha2_ProviderOptions(in *ProviderOptions, out *bmcv2.ProviderOptions, s conversion.Scope) error {
	*out = bmcv2.ProviderOptions{}
	if in.Redfish != nil {
		out.Redfish = &bmcv2.RedfishOptions{}
		if err := Convert_v1alpha1_RedfishOptions_To_v1alpha2_RedfishOptions(in.Redfish, out.Redfish, s); err != nil {
			return err
		}
	}
	if in.IPMITOOL != nil {
		out.IPMITool = &bmcv2.IPMITOOLOptions{}
		if err := Convert_v1alpha1_IPMITOOLOptions_To_v1alpha2_IPMITOOLOptions(in.IPMITOOL, out.IPMITool, s); err != nil {
			return err
		}
	}
	if in.IntelAMT != nil {
		out.IntelAMT = &bmcv2.IntelAMTOptions{}
		if err := Convert_v1alpha1_IntelAMTOptions_To_v1alpha2_IntelAMTOptions(in.IntelAMT, out.IntelAMT, s); err != nil {
			return err
		}
	}
	if in.HomeAssistant != nil {
		out.HomeAssistant = &bmcv2.HomeAssistantOptions{}
		if err := Convert_v1alpha1_HomeAssistantOptions_To_v1alpha2_HomeAssistantOptions(in.HomeAssistant, out.HomeAssistant, s); err != nil {
			return err
		}
	}
	if in.RPC != nil {
		out.RPC = &bmcv2.RPCOptions{}
		if err := Convert_v1alpha1_RPCOptions_To_v1alpha2_RPCOptions(in.RPC, out.RPC, s); err != nil {
			return err
		}
	}
	return nil
}

// providerNames are the v1alpha1 provider names, lower case, as v1alpha2 spells them. bmclib registers
// two IPMI providers, and v1alpha1's "ipmi" names both.
var providerNames = map[string][]bmcv2.ProviderName{
	"ipmi":          {bmcv2.ProviderNameIPMITool, bmcv2.ProviderNameIPMI},
	"ipmitool":      {bmcv2.ProviderNameIPMITool},
	"asrockrack":    {bmcv2.ProviderNameASRockRack},
	"gofish":        {bmcv2.ProviderNameRedfish},
	"redfish":       {bmcv2.ProviderNameRedfish},
	"intelamt":      {bmcv2.ProviderNameIntelAMT},
	"dell":          {bmcv2.ProviderNameDell},
	"lenovo":        {bmcv2.ProviderNameLenovo},
	"compal":        {bmcv2.ProviderNameCompal},
	"supermicro":    {bmcv2.ProviderNameSupermicro},
	"openbmc":       {bmcv2.ProviderNameOpenBMC},
	"homeassistant": {bmcv2.ProviderNameHomeAssistant},
	"rpc":           {bmcv2.ProviderNameRPC},
}

func expandProviders(in []ProviderName) ([]bmcv2.ProviderName, error) {
	var out []bmcv2.ProviderName
	for _, n := range in {
		names, ok := providerNames[strings.ToLower(string(n))]
		if !ok {
			return nil, convert.NotConvertible("provider %q has no v1alpha2 name", n)
		}
		for _, name := range names {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out, nil
}

// Convert_v1alpha1_ProviderOptions_To_v1alpha2_ProviderSelection converts the provider order and limit
// of a v1alpha1 connection, which it holds with the provider options, to the providerSelection of a
// v1alpha2 one: providers limits the providers and is policy Only, with the preferred ones first, and
// preferredOrder alone is policy Prefer. Without either, out has no providers and the connection has no
// providerSelection.
func Convert_v1alpha1_ProviderOptions_To_v1alpha2_ProviderSelection(in *ProviderOptions, out *bmcv2.ProviderSelection, _ conversion.Scope) error {
	*out = bmcv2.ProviderSelection{}
	preferred, err := expandProviders(in.PreferredOrder)
	if err != nil {
		return err
	}
	only, err := expandProviders(in.Providers)
	if err != nil {
		return err
	}
	switch {
	case len(only) > 0:
		// Only the listed providers are used, the preferred ones first.
		var ordered []bmcv2.ProviderName
		for _, p := range preferred {
			if slices.Contains(only, p) {
				ordered = append(ordered, p)
			}
		}
		for _, p := range only {
			if !slices.Contains(ordered, p) {
				ordered = append(ordered, p)
			}
		}
		*out = bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyOnly, Providers: ordered}
	case len(preferred) > 0:
		*out = bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyPrefer, Providers: preferred}
	}
	return nil
}

// checkPort reports a port v1alpha2, which validates it, cannot hold.
func checkPort(p int, what string) error {
	if p < 0 || p > 65535 {
		return convert.NotConvertible("%s port %d is not a port number", what, p)
	}
	return nil
}

// Convert_v1alpha1_RedfishOptions_To_v1alpha2_RedfishOptions converts the options of the Redfish
// provider. A v1alpha1 false is a v1alpha2 unset.
func Convert_v1alpha1_RedfishOptions_To_v1alpha2_RedfishOptions(in *RedfishOptions, out *bmcv2.RedfishOptions, _ conversion.Scope) error {
	if err := checkPort(in.Port, "redfish"); err != nil {
		return err
	}
	*out = bmcv2.RedfishOptions{Port: int32(in.Port), SystemName: in.SystemName} //nolint:gosec // checkPort bounds it
	if in.UseBasicAuth {
		out.UseBasicAuth = convert.Ptr(true)
	}
	if in.DisableEtagMatch {
		out.EtagMatchDisabled = convert.Ptr(true)
	}
	return nil
}

// Convert_v1alpha1_IPMITOOLOptions_To_v1alpha2_IPMITOOLOptions converts the options of the ipmitool
// provider. The generated conversion would truncate a port v1alpha2 cannot hold.
func Convert_v1alpha1_IPMITOOLOptions_To_v1alpha2_IPMITOOLOptions(in *IPMITOOLOptions, out *bmcv2.IPMITOOLOptions, s conversion.Scope) error {
	if err := checkPort(in.Port, "ipmi"); err != nil {
		return err
	}
	return autoConvert_v1alpha1_IPMITOOLOptions_To_v1alpha2_IPMITOOLOptions(in, out, s)
}

// Convert_v1alpha1_IntelAMTOptions_To_v1alpha2_IntelAMTOptions converts the options of the Intel AMT
// provider. The generated conversion would truncate a port v1alpha2 cannot hold.
func Convert_v1alpha1_IntelAMTOptions_To_v1alpha2_IntelAMTOptions(in *IntelAMTOptions, out *bmcv2.IntelAMTOptions, s conversion.Scope) error {
	if err := checkPort(in.Port, "intelAMT"); err != nil {
		return err
	}
	return autoConvert_v1alpha1_IntelAMTOptions_To_v1alpha2_IntelAMTOptions(in, out, s)
}

// Convert_v1alpha1_HomeAssistantOptions_To_v1alpha2_HomeAssistantOptions converts the options of the
// Home Assistant provider. The generated conversion would truncate a delay v1alpha2 cannot hold.
func Convert_v1alpha1_HomeAssistantOptions_To_v1alpha2_HomeAssistantOptions(in *HomeAssistantOptions, out *bmcv2.HomeAssistantOptions, s conversion.Scope) error {
	if in.PowerOperationDelaySeconds > math.MaxInt32 {
		return convert.NotConvertible("homeassistant powerOperationDelaySeconds %d is too large", in.PowerOperationDelaySeconds)
	}
	return autoConvert_v1alpha1_HomeAssistantOptions_To_v1alpha2_HomeAssistantOptions(in, out, s)
}

// Convert_v1alpha1_RPCOptions_To_v1alpha2_RPCOptions converts the options of the RPC provider. A
// v1alpha1 false is a v1alpha2 unset.
func Convert_v1alpha1_RPCOptions_To_v1alpha2_RPCOptions(in *RPCOptions, out *bmcv2.RPCOptions, s conversion.Scope) error {
	*out = bmcv2.RPCOptions{ConsumerURL: in.ConsumerURL}
	if in.LogNotificationsDisabled {
		out.LogNotificationsDisabled = convert.Ptr(true)
	}
	if in.Request != nil {
		out.Request = &bmcv2.RequestOpts{}
		if err := Convert_v1alpha1_RequestOpts_To_v1alpha2_RequestOpts(in.Request, out.Request, s); err != nil {
			return err
		}
	}
	if in.Experimental != nil {
		out.Experimental = &bmcv2.ExperimentalOpts{}
		if err := Convert_v1alpha1_ExperimentalOpts_To_v1alpha2_ExperimentalOpts(in.Experimental, out.Experimental, s); err != nil {
			return err
		}
	}
	if in.Signature != nil {
		out.Signature = &bmcv2.SignatureOpts{}
		if err := Convert_v1alpha1_SignatureOpts_To_v1alpha2_SignatureOpts(in.Signature, out.Signature, s); err != nil {
			return err
		}
	}
	if in.HMAC != nil {
		out.HMAC = &bmcv2.HMACOpts{}
		if err := Convert_v1alpha1_HMACOpts_To_v1alpha2_HMACOpts(in.HMAC, out.HMAC, s); err != nil {
			return err
		}
	}
	return nil
}

// Convert_v1alpha1_RequestOpts_To_v1alpha2_RequestOpts converts the HTTP request options of the RPC
// provider, which are the same in both versions. conversion-gen cannot generate it without unsafe
// pointer conversions: it has no conversion for the values of an http.Header.
func Convert_v1alpha1_RequestOpts_To_v1alpha2_RequestOpts(in *RequestOpts, out *bmcv2.RequestOpts, _ conversion.Scope) error {
	*out = bmcv2.RequestOpts{
		HTTPContentType: in.HTTPContentType,
		HTTPMethod:      in.HTTPMethod,
		TimestampFormat: in.TimestampFormat,
		TimestampHeader: in.TimestampHeader,
	}
	if len(in.StaticHeaders) > 0 {
		out.StaticHeaders = in.StaticHeaders.Clone()
	}
	return nil
}

// Convert_v1alpha1_SignatureOpts_To_v1alpha2_SignatureOpts converts the signature options of the RPC
// provider. A v1alpha1 false is a v1alpha2 unset.
func Convert_v1alpha1_SignatureOpts_To_v1alpha2_SignatureOpts(in *SignatureOpts, out *bmcv2.SignatureOpts, _ conversion.Scope) error {
	*out = bmcv2.SignatureOpts{HeaderName: in.HeaderName, IncludedPayloadHeaders: slices.Clone(in.IncludedPayloadHeaders)}
	if in.AppendAlgoToHeaderDisabled {
		out.AppendAlgorithmToHeaderDisabled = convert.Ptr(true)
	}
	return nil
}

// Convert_v1alpha1_HMACOpts_To_v1alpha2_HMACOpts converts the HMAC options of the RPC provider. The
// Secrets are in the namespace of the object that holds the connection (see
// Convert_v1alpha1_Connection_To_v1alpha2_Connection), and v1alpha2 names the key Rufio reads from
// them. A v1alpha1 false is a v1alpha2 unset.
func Convert_v1alpha1_HMACOpts_To_v1alpha2_HMACOpts(in *HMACOpts, out *bmcv2.HMACOpts, s conversion.Scope) error {
	*out = bmcv2.HMACOpts{}
	if in.PrefixSigDisabled {
		out.AlgorithmPrefixDisabled = convert.Ptr(true)
	}
	for alg, refs := range in.Secrets {
		if out.SecretRefs == nil {
			out.SecretRefs = bmcv2.HMACSecretRefs{}
		}
		for _, ref := range refs {
			if err := sameNamespace(s, "HMAC Secret", ref.Namespace, ref.Name); err != nil {
				return err
			}
			// Rufio reads the key "secret" of an HMAC Secret.
			out.SecretRefs[bmcv2.HMACAlgorithm(alg)] = append(out.SecretRefs[bmcv2.HMACAlgorithm(alg)], bmcv2.SecretKeyReference{Name: ref.Name, Key: "secret"})
		}
	}
	return nil
}
