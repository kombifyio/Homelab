package apprecipe

import "sort"

// Effects of a finding, from harmless to final.
const (
	// EffectNote: worth knowing, nothing is lost.
	EffectNote = "note"
	// EffectChanged: the document runs the application without this part.
	EffectChanged = "changed"
	// EffectRefused: an own application never gets this.
	EffectRefused = "refused"
)

// Finding is one part of the source that the document does not carry as it is.
type Finding struct {
	Code   string `json:"code"`
	Effect string `json:"effect"`
	// Part names where it stands, never a value.
	Part    string `json:"part"`
	Message string `json:"message"`
}

// Finding codes.
const (
	codeStartUnclear     = "start_command_unclear"
	codeConfigFile       = "config_file"
	codeMissingFile      = "missing_config_file"
	codeDataFile         = "data_file"
	codeStartScript      = "start_script"
	codeFurtherAddress   = "further_address"
	codeAddressPort      = "address_without_port"
	codeAddressUnclear   = "address_unclear"
	codePathRoute        = "path_route"
	codeEnteredSecret    = "entered_secret"
	codeMixedSecret      = "mixed_secret"
	codeDockerSocket     = "docker_socket"
	codePrivileged       = "privileged"
	codeHostNetwork      = "host_network"
	codeSharedNamespace  = "shared_namespace"
	codeCapability       = "capability"
	codeDevice           = "device"
	codeSecurityOption   = "security_option"
	codeKernelSetting    = "kernel_setting"
	codeHostPath         = "host_path"
	codeHostSystemPath   = "host_system_path"
	codeSystemMount      = "system_mount"
	codeNetworkStorage   = "network_storage"
	codeSharedVolume     = "shared_volume"
	codeVolumesFrom      = "volumes_from"
	codeBuild            = "build"
	codeIncludes         = "includes_other_files"
	codeSecretFile       = "secret_file"
	codeEnvironmentFile  = "environment_file"
	codeSecretInCommand  = "secret_in_command"
	codeDerivedSecret    = "derived_secret"
	codeOneShot          = "one_shot_service"
	codeTooManyServices  = "too_many_services"
	codeEnvironmentName  = "environment_name"
	codeEnvironmentValue = "environment_value"
	codeEnvironmentSize  = "too_many_settings"
	codeImageReference   = "image_reference"
	codeNoWebPage        = "no_web_page"
	codeTLSUpstream      = "tls_only_web_port"
	codeServiceName      = "service_name"
	codeUnsupportedKey   = "unsupported_setting"
	codeNotAdmitted      = "document_not_admitted"
	codeExtraPort        = "extra_port"
	codeEmptyStorage     = "storage_starts_empty"
	codeExternalStorage  = "existing_storage"
	codeExternalNetwork  = "existing_network"
	codeHostTime         = "host_time"
	codeUser             = "user"
	codeTemporaryFolder  = "temporary_folder"
	codeLimits           = "resource_limits"
	codeHostAccess       = "server_access"
	codeName             = "name_resolution"
	codeReplicas         = "replicas"
	codeProfileService   = "optional_service"
	codeImageStorage     = "image_storage"
	codeMovingTag        = "moving_tag"
	codeMemoryUnknown    = "memory_unknown"
	codeAddressReplaced  = "address_replaced"
	codeFixedPassword    = "fixed_password"
	codeSecretFormat     = "secret_format_assumed"
	codeSettingLeftOut   = "setting_left_out"
)

// findingCatalog is the one place that says what each part means for the
// document. A document version that carries a further part changes its line here
// and adds the part to documentBuilder.
var findingCatalog = map[string]struct{ effect, message string }{
	codeDockerSocket:     {EffectRefused, "It asks for the Docker socket, which controls the whole server. An application never gets it automatically."},
	codePrivileged:       {EffectRefused, "It asks for a privileged container, which has the rights of the server itself."},
	codeHostNetwork:      {EffectRefused, "It uses the server's own network instead of a private one."},
	codeSharedNamespace:  {EffectRefused, "It shares processes, users or the network with the server or another container."},
	codeCapability:       {EffectRefused, "It asks for additional kernel rights."},
	codeDevice:           {EffectRefused, "It needs a device of the server, such as a graphics card or a USB stick."},
	codeSecurityOption:   {EffectRefused, "It switches a protection of the container off."},
	codeKernelSetting:    {EffectRefused, "It changes kernel settings."},
	codeHostPath:         {EffectRefused, "It uses a folder of the server. An own application keeps its data in its own storage. If the folder only holds the application's own data, name a volume in its place."},
	codeHostSystemPath:   {EffectRefused, "It reads system folders of the server."},
	codeSystemMount:      {EffectRefused, "It keeps a system folder of the container, which the document contract refuses."},
	codeNetworkStorage:   {EffectRefused, "Its storage lies on another device."},
	codeSharedVolume:     {EffectRefused, "Several containers share one storage. Each container of an own application has its own."},
	codeVolumesFrom:      {EffectRefused, "It takes over the storage of another container."},
	codeBuild:            {EffectRefused, "It builds its image itself. An own application runs a published image."},
	codeIncludes:         {EffectRefused, "It includes other files, which are never read."},
	codeSecretFile:       {EffectRefused, "It reads a secret from a file. An own application receives its secrets as variables."},
	codeEnvironmentFile:  {EffectRefused, "It reads its settings from a separate file, which is not part of this text. Put the settings into the environment of the service."},
	codeSecretInCommand:  {EffectRefused, "It passes a password on the command line, where every process could read it. Only a shell inside the container can read it from a variable instead, and this image is not known to have one."},
	codeMissingFile:      {EffectRefused, "The container reads a configuration file this source names but does not contain. Draft from a Compose text that holds it: a config with its text under configs.<name>.content, and the service reading that config at this path in place of the file."},
	codeDataFile:         {EffectRefused, "It keeps its data in a single file beside the Compose file. An own application keeps whole folders: name a volume for the folder of the file."},
	codeStartScript:      {EffectRefused, "It adds a start script the image only runs when the file may be executed. Files of an own application can only be read."},
	codeStartUnclear:     {EffectRefused, "Its start command cannot be read with certainty. Write it as a list of arguments."},
	codeAddressUnclear:   {EffectRefused, "It names a further address of the application, and the source does not say what answers there."},
	codePathRoute:        {EffectRefused, "Paths of one address lead to different containers. Each address of an own application leads to one."},
	codeMixedSecret:      {EffectRefused, "One setting joins a password the server makes with a secret a person enters."},
	codeFixedPassword:    {EffectRefused, "It signs in to one of its own containers with that container's built-in password, which a document never holds. Give that container a password of its own in its environment."},
	codeDerivedSecret:    {EffectRefused, "It needs a value calculated from another secret, such as a signed token or a password hash."},
	codeOneShot:          {EffectRefused, "It has a container that runs once and ends, for example for a migration. The containers of an own application keep running."},
	codeTooManyServices:  {EffectRefused, "It has more than eight containers."},
	codeEnvironmentName:  {EffectRefused, "The name of a setting has characters the document contract refuses."},
	codeEnvironmentValue: {EffectRefused, "A setting has several lines or is too long for the document contract."},
	codeEnvironmentSize:  {EffectRefused, "A container has more than 64 settings."},
	codeImageReference:   {EffectRefused, "The image is not named as a public registry image."},
	codeNoWebPage:        {EffectRefused, "It has no web page. An own application answers over HTTP."},
	codeTLSUpstream:      {EffectRefused, "Its web page speaks only TLS inside the container. An own application answers over plain HTTP behind the homelab's TLS."},
	codeServiceName:      {EffectRefused, "A container name cannot be carried over without breaking how the containers find each other."},
	codeUnsupportedKey:   {EffectRefused, "It uses a Compose setting an own application does not have."},
	codeNotAdmitted:      {EffectRefused, "The document contract refuses the result."},

	codeFurtherAddress:  {EffectChanged, "This container gets a web address of its own, with a homelab sign-in of its own. A page of another address that calls it in the background gets no answer until the sign-in is turned off for this address, which then answers in the home network only."},
	codeAddressPort:     {EffectChanged, "The source gives this container a further address without a port. The address is left out."},
	codeExtraPort:       {EffectChanged, "It publishes a further port on the server. An own application answers on its web addresses only; this port stays closed."},
	codeEmptyStorage:    {EffectChanged, "A folder beside the Compose file becomes the application's own storage. It starts empty: existing files are not taken along."},
	codeExternalStorage: {EffectChanged, "It uses storage that already exists. The new application starts with empty storage of its own."},
	codeExternalNetwork: {EffectChanged, "It joins a network that already exists. The new application cannot reach other containers there."},
	codeUser:            {EffectChanged, "It sets the user of the container. The image's own user is used instead."},
	codeTemporaryFolder: {EffectChanged, "It keeps temporary folders in memory. They lie in the container instead."},
	codeLimits:          {EffectChanged, "It changes process or memory limits that are not carried over."},
	codeHostAccess:      {EffectChanged, "It can address the server itself. An own application cannot reach it."},
	codeName:            {EffectChanged, "It sets its own name servers. The homelab's are used instead."},
	codeReplicas:        {EffectChanged, "It runs a container several times. An own application runs it once."},
	codeProfileService:  {EffectChanged, "A container starts only on request in the source. It is left out."},

	codeConfigFile:      {EffectNote, "The document delivers this configuration file. The application can read it, not change it."},
	codeEnteredSecret:   {EffectNote, "Somebody has to enter this secret. Homelab cannot hand an entered secret to the server yet and refuses to create an application that names one."},
	codeHostTime:        {EffectNote, "It takes the time zone from the server. Set the time zone as a setting instead."},
	codeImageStorage:    {EffectNote, "The image itself keeps this folder, so the document keeps it too."},
	codeMovingTag:       {EffectNote, "The image tag moves. The review pins the exact image; for later updates a version number is better."},
	codeAddressReplaced: {EffectNote, "The setting names a placeholder or a local address. It gets the application's own address in the homelab instead."},
	codeSecretFormat:    {EffectNote, "The source does not say how this secret has to look. A random value of 32 letters and digits is used."},
	codeSettingLeftOut:  {EffectNote, "The setting is empty in the source and left out."},
	codeMemoryUnknown:   {EffectNote, "The source states no memory limits. The default of 512 MiB per container applies."},
}

// maxFindings bounds what a draft reports. What decides it is never dropped:
// past the bound only an effect that already stands is left out.
const maxFindings = 200

// findings collects each code once per part.
type findings struct{ list []Finding }

func (f *findings) add(code, part string) {
	entry := findingCatalog[code]
	if len(f.list) >= maxFindings && f.has(entry.effect) {
		return
	}
	for _, existing := range f.list {
		if existing.Code == code && existing.Part == part {
			return
		}
	}
	f.list = append(f.list, Finding{Code: code, Effect: entry.effect, Part: part, Message: entry.message})
}

func (f *findings) has(effect string) bool {
	for _, finding := range f.list {
		if finding.Effect == effect {
			return true
		}
	}
	return false
}

var effectOrder = map[string]int{EffectRefused: 0, EffectChanged: 1, EffectNote: 2}

// sorted lists what decides the draft first.
func (f *findings) sorted() []Finding {
	list := append([]Finding{}, f.list...)
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Effect != list[j].Effect {
			return effectOrder[list[i].Effect] < effectOrder[list[j].Effect]
		}
		if list[i].Part != list[j].Part {
			return list[i].Part < list[j].Part
		}
		return list[i].Code < list[j].Code
	})
	return list
}
