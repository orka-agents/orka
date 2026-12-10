package main

import (
	"errors"
	"fmt"
	"go/types"
	"sort"
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

type model struct {
	revision int
	services []*service
	records  []*record
	families []*family
	unserved []*unservedMethod
}

type family struct {
	name  string
	since int
}

type unservedMethod struct {
	name   string
	family string
	sig    *types.Signature
}

const (
	contractState     = "state"
	contractArtifacts = "artifacts"
	contractBoth      = "both"
)

type service struct {
	desc       protoreflect.ServiceDescriptor
	name       string
	interfaces []*types.TypeName
	contract   string
	methods    []*rpcMethod
}

type streamShape int

const (
	streamNone streamShape = iota
	streamUpload
	streamDownload
	streamList
)

type rpcMethod struct {
	service    *service
	desc       protoreflect.MethodDescriptor
	name       string
	sig        *types.Signature
	kind       storagev1.MethodKind
	class      storagev1.CallClass
	since      int
	stream     streamShape
	itemBlobs  bool
	params     []*binding
	request    *record
	results    []*binding
	writeBacks []*writeBack
	library    []protoreflect.FieldDescriptor
	family     string
}

type writeBack struct {
	param *binding
	field protoreflect.FieldDescriptor
	conv  *conversion
}

type lookupMethod func(name string) (storagev1.MethodInfo, bool)

var methodKinds = map[storagepb.MethodKind]storagev1.MethodKind{
	storagepb.MethodKind_METHOD_KIND_READ:  storagev1.MethodRead,
	storagepb.MethodKind_METHOD_KIND_WRITE: storagev1.MethodWrite,
	storagepb.MethodKind_METHOD_KIND_ADMIN: storagev1.MethodAdmin,
}

type binding struct {
	goName string
	goType types.Type
	field  protoreflect.FieldDescriptor
	conv   *conversion
	since  int
}

type record struct {
	name   string
	goType *types.Named
	desc   protoreflect.MessageDescriptor
	fields []*binding
}

type builder struct {
	contract *types.Package
	catalog  lookupMethod
	revision int
	messages map[protoreflect.FullName]protoreflect.MessageDescriptor
	services []protoreflect.ServiceDescriptor
	records  map[string]*record
	problems []string
}

func (b *builder) problemf(format string, args ...any) {
	b.problems = append(b.problems, fmt.Sprintf(format, args...))
}

func buildModel(contract *types.Package, catalog lookupMethod, files []protoreflect.FileDescriptor, revision int) (*model, error) {
	b := &builder{
		contract: contract,
		catalog:  catalog,
		revision: revision,
		messages: map[protoreflect.FullName]protoreflect.MessageDescriptor{},
		records:  map[string]*record{},
	}
	if revision < 1 {
		b.problemf("ProtocolRevision %d must be at least 1", revision)
	}
	for _, file := range files {
		for index := 0; index < file.Messages().Len(); index++ {
			message := file.Messages().Get(index)
			b.messages[message.FullName()] = message
		}
		for index := 0; index < file.Services().Len(); index++ {
			b.services = append(b.services, file.Services().Get(index))
		}
	}
	sort.Slice(b.services, func(i, j int) bool { return b.services[i].FullName() < b.services[j].FullName() })

	m := &model{revision: revision}
	methodMessages := map[protoreflect.FullName]bool{}
	streamed := map[protoreflect.FullName]bool{}
	mapped := map[string]string{}
	for _, desc := range b.services {
		svc := b.buildService(desc, mapped)
		if svc == nil {
			continue
		}
		m.services = append(m.services, svc)
		for _, method := range svc.methods {
			methodMessages[method.desc.Input().FullName()] = true
			methodMessages[method.desc.Output().FullName()] = true
			if method.stream != streamNone {
				for _, message := range []protoreflect.MessageDescriptor{method.desc.Input(), method.desc.Output()} {
					for _, path := range blobPaths(message, nil, map[protoreflect.FullName]bool{}) {
						streamed[path.fields[len(path.fields)-1].FullName()] = true
					}
				}
			}
		}
	}

	names := make([]string, 0, len(b.messages))
	for name := range b.messages {
		names = append(names, string(name))
	}
	sort.Strings(names)
	for _, name := range names {
		message := b.messages[protoreflect.FullName(name)]
		for index := 0; index < message.Fields().Len(); index++ {
			if field := message.Fields().Get(index); blobField(field) && !streamed[field.FullName()] {
				b.problemf("blob field %s is not the blob of a streaming RPC", field.FullName())
			}
		}
		if methodMessages[message.FullName()] || wireOnly(message) {
			continue
		}
		b.record(string(message.Name()), message.FullName())
	}
	b.buildFamilies(m)
	if len(b.problems) > 0 {
		sort.Strings(b.problems)
		return nil, errors.New("the Go contract and the wire do not match:\n  " + strings.Join(b.problems, "\n  "))
	}
	recordNames := make([]string, 0, len(b.records))
	for name := range b.records {
		recordNames = append(recordNames, name)
	}
	sort.Strings(recordNames)
	for _, name := range recordNames {
		m.records = append(m.records, b.records[name])
	}
	return m, nil
}

func wireOnly(message protoreflect.MessageDescriptor) bool {
	value, _ := proto.GetExtension(message.Options(), storagepb.E_WireOnly).(bool)
	return value
}

func libraryField(field protoreflect.FieldDescriptor) bool {
	value, _ := proto.GetExtension(field.Options(), storagepb.E_Library).(bool)
	return value
}

func fieldSince(field protoreflect.FieldDescriptor) int {
	value, _ := proto.GetExtension(field.Options(), storagepb.E_Since).(int32)
	return int(value)
}

func writeBackField(field protoreflect.FieldDescriptor) bool {
	value, _ := proto.GetExtension(field.Options(), storagepb.E_WriteBack).(bool)
	return value
}

func blobField(field protoreflect.FieldDescriptor) bool {
	value, _ := proto.GetExtension(field.Options(), storagepb.E_Blob).(bool)
	return value
}

func listField(field protoreflect.FieldDescriptor) bool {
	value, _ := proto.GetExtension(field.Options(), storagepb.E_List).(bool)
	return value
}

func topLevelLists(paths []listPath) []protoreflect.FieldDescriptor {
	var found []protoreflect.FieldDescriptor
	for _, path := range paths {
		if len(path.fields) == 1 {
			found = append(found, path.fields[0])
		}
	}
	return found
}

type listPath struct {
	fields  []protoreflect.FieldDescriptor
	problem string
}

func listPaths(message protoreflect.MessageDescriptor, prefix []protoreflect.FieldDescriptor,
	visiting map[protoreflect.FullName]bool) []listPath {
	if visiting[message.FullName()] {
		return nil
	}
	visiting[message.FullName()] = true
	defer delete(visiting, message.FullName())
	var paths []listPath
	for index := range message.Fields().Len() {
		field := message.Fields().Get(index)
		path := append(append([]protoreflect.FieldDescriptor(nil), prefix...), field)
		if listField(field) {
			found := listPath{fields: path}
			if !field.IsList() || field.Kind() != protoreflect.MessageKind {
				found.problem = fmt.Sprintf("list field %s must be a repeated message field", field.FullName())
			}
			paths = append(paths, found)
			continue
		}
		nested := field.Message()
		if field.IsMap() {
			nested = field.MapValue().Message()
		}
		if nested == nil {
			continue
		}
		for _, inner := range listPaths(nested, path, visiting) {
			if inner.problem == "" && (field.IsList() || field.IsMap() || field.ContainingOneof() != nil) {
				inner.problem = fmt.Sprintf("list field %s is inside list, map or oneof field %s",
					inner.fields[len(inner.fields)-1].FullName(), field.FullName())
			}
			paths = append(paths, inner)
		}
	}
	return paths
}

func fieldGoName(field protoreflect.FieldDescriptor) string {
	value, _ := proto.GetExtension(field.Options(), storagepb.E_GoName).(string)
	return value
}

func (b *builder) buildService(desc protoreflect.ServiceDescriptor, mapped map[string]string) *service {
	svc := &service{desc: desc, name: string(desc.Name())}
	interfaceNames, _ := proto.GetExtension(desc.Options(), storagepb.E_GoInterface).([]string)
	if len(interfaceNames) == 0 {
		b.problemf("service %s names no Go interface", desc.Name())
		return nil
	}
	goMethods := map[string]*types.Func{}
	inState, inArtifacts := true, true
	for _, name := range interfaceNames {
		object, ok := b.contract.Scope().Lookup(name).(*types.TypeName)
		if !ok {
			b.problemf("service %s names %s, which is not a contract type", desc.Name(), name)
			continue
		}
		iface, ok := object.Type().Underlying().(*types.Interface)
		if !ok {
			b.problemf("service %s names %s, which is not an interface", desc.Name(), name)
			continue
		}
		svc.interfaces = append(svc.interfaces, object)
		inState = inState && b.providerImplements("StateProvider", iface)
		inArtifacts = inArtifacts && b.providerImplements("ArtifactProvider", iface)
		for goMethod := range iface.Methods() {
			goMethods[goMethod.Name()] = goMethod
		}
	}
	switch {
	case inState && inArtifacts:
		svc.contract = contractBoth
	case inState:
		svc.contract = contractState
	case inArtifacts:
		svc.contract = contractArtifacts
	default:
		b.problemf("service %s mixes state.v1 and artifacts.v1 interfaces; a service serves one contract part or both", desc.Name())
	}

	rpcs := map[string]protoreflect.MethodDescriptor{}
	for index := 0; index < desc.Methods().Len(); index++ {
		rpc := desc.Methods().Get(index)
		rpcs[string(rpc.Name())] = rpc
		if _, ok := goMethods[string(rpc.Name())]; !ok {
			b.problemf("RPC %s has no method in the Go interfaces of service %s", rpc.FullName(), desc.Name())
		}
	}
	names := make([]string, 0, len(goMethods))
	for name := range goMethods {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rpc, ok := rpcs[name]
		if !ok {
			b.problemf("method %s has no RPC in service %s", name, desc.Name())
			continue
		}
		if previous, ok := mapped[name]; ok {
			b.problemf("method %s is served by both %s and %s", name, previous, desc.Name())
			continue
		}
		mapped[name] = string(desc.Name())
		if method := b.buildMethod(svc, rpc, goMethods[name]); method != nil {
			svc.methods = append(svc.methods, method)
		}
	}
	return svc
}

func (b *builder) buildFamilies(m *model) {
	rpcs := map[string]*rpcMethod{}
	for _, svc := range m.services {
		for _, method := range svc.methods {
			rpcs[method.name] = method
		}
	}
	seen := map[string]*family{}
	owner := map[string]string{}
	for _, provider := range []string{"StateProvider", "ArtifactProvider"} {
		object, ok := b.contract.Scope().Lookup(provider).(*types.TypeName)
		if !ok {
			b.problemf("the contract declares no %s", provider)
			continue
		}
		iface, ok := object.Type().Underlying().(*types.Interface)
		if !ok {
			b.problemf("%s is not an interface", provider)
			continue
		}
		if iface.NumExplicitMethods() > 0 {
			b.problemf("%s declares methods of its own; every method belongs to an embedded family", provider)
		}
		for embedded := range iface.EmbeddedTypes() {
			named, ok := embedded.(*types.Named)
			if !ok {
				b.problemf("%s embeds %s, which is not a named interface", provider, embedded)
				continue
			}
			name := named.Obj().Name()
			if _, ok := seen[name]; ok {
				continue
			}
			fam := &family{name: name}
			seen[name] = fam
			m.families = append(m.families, fam)
			complete := true
			for goMethod := range named.Underlying().(*types.Interface).Methods() {
				if _, ok := owner[goMethod.Name()]; !ok {
					owner[goMethod.Name()] = name
				}
				rpc, ok := rpcs[goMethod.Name()]
				if !ok {
					complete = false
					continue
				}
				fam.since = max(fam.since, rpc.since)
				for _, param := range rpc.params {
					fam.since = max(fam.since, param.since)
				}
			}
			if !complete {
				fam.since = 0
			}
		}
	}
	for name, familyName := range owner {
		if rpc, ok := rpcs[name]; ok {
			rpc.family = familyName
			continue
		}
		object, _, _ := types.LookupFieldOrMethod(b.contract.Scope().Lookup(familyName).Type(), false, b.contract, name)
		goMethod, ok := object.(*types.Func)
		if !ok {
			b.problemf("family %s has no method %s", familyName, name)
			continue
		}
		sig := goMethod.Type().(*types.Signature)
		if results := sig.Results(); results.Len() == 0 || !types.Identical(results.At(results.Len()-1).Type(), types.Universe.Lookup("error").Type()) {
			b.problemf("method %s of family %s does not return an error last", name, familyName)
			continue
		}
		m.unserved = append(m.unserved, &unservedMethod{name: name, family: familyName, sig: sig})
	}
	sort.Slice(m.unserved, func(i, j int) bool { return m.unserved[i].name < m.unserved[j].name })
	for _, svc := range m.services {
		for _, method := range svc.methods {
			if method.family == "" {
				b.problemf("method %s has an RPC but belongs to no contract part", method.name)
			}
		}
	}
}

func (b *builder) providerImplements(provider string, iface *types.Interface) bool {
	object, ok := b.contract.Scope().Lookup(provider).(*types.TypeName)
	if !ok {
		b.problemf("the contract declares no %s", provider)
		return false
	}
	return types.Implements(object.Type(), iface)
}

func (b *builder) buildMethod(svc *service, rpc protoreflect.MethodDescriptor, goMethod *types.Func) *rpcMethod {
	sig := goMethod.Type().(*types.Signature)
	method := &rpcMethod{service: svc, desc: rpc, name: goMethod.Name(), sig: sig}
	where := string(rpc.FullName())
	switch {
	case rpc.IsStreamingClient() && rpc.IsStreamingServer():
		b.problemf("%s streams in both directions, which the wire does not use", where)
		return nil
	case rpc.IsStreamingClient():
		method.stream = streamUpload
	case rpc.IsStreamingServer() && len(listPaths(rpc.Output(), nil, map[protoreflect.FullName]bool{})) > 0:
		method.stream = streamList
	case rpc.IsStreamingServer():
		method.stream = streamDownload
	}
	if rpc.Input().Name() != protoreflect.Name(method.name+"Request") ||
		rpc.Output().Name() != protoreflect.Name(method.name+"Response") {
		b.problemf("%s must take %sRequest and return %sResponse", where, method.name, method.name)
		return nil
	}
	b.checkCatalog(method, rpc)
	if method.stream == streamUpload && method.kind != storagev1.MethodWrite {
		b.problemf("%s streams its request, so it must be a write", where)
	}
	if (method.stream == streamDownload || method.stream == streamList) && method.kind != storagev1.MethodRead {
		b.problemf("%s streams its response, so it must be a read", where)
	}
	since, _ := proto.GetExtension(rpc.Options(), storagepb.E_RpcSince).(int32)
	method.since = int(since)
	if method.since < 1 || method.since > b.revision {
		b.problemf("%s has rpc_since %d outside 1 to %d", where, method.since, b.revision)
	}
	if sig.Variadic() {
		b.problemf("method %s is variadic", method.name)
		return nil
	}

	b.checkBlobs(method)
	if !b.bindParams(method) || !b.bindResults(method) {
		return nil
	}
	return method
}

func (b *builder) checkCatalog(method *rpcMethod, rpc protoreflect.MethodDescriptor) {
	where := string(rpc.FullName())
	wireKind, _ := proto.GetExtension(rpc.Options(), storagepb.E_Kind).(storagepb.MethodKind)
	kind, declared := methodKinds[wireKind]
	if !declared {
		b.problemf("%s declares no kind", where)
	}
	method.kind = kind
	info, ok := b.catalog(method.name)
	if !ok {
		b.problemf("method %s is not in the contract's method catalog", method.name)
		return
	}
	if declared && info.Kind != kind {
		b.problemf("%s declares kind %s but the method catalog gives %s", where, kind, info.Kind)
	}
	method.class = info.Class
	if (method.stream == streamUpload || method.stream == streamDownload) && info.Class != storagev1.CallBulk {
		b.problemf("%s streams a blob, but the method catalog gives class %s rather than bulk", where, info.Class)
	}
	part := map[string]string{contractState: storagev1.StateContract, contractArtifacts: storagev1.ArtifactsContract}[method.service.contract]
	if info.Contract != part {
		b.problemf("the method catalog gives %s contract part %q, but service %s serves %q",
			method.name, info.Contract, method.service.name, part)
	}
}

func (b *builder) checkBlobs(method *rpcMethod) {
	where := string(method.desc.FullName())
	request := blobPaths(method.desc.Input(), nil, map[protoreflect.FullName]bool{})
	response := blobPaths(method.desc.Output(), nil, map[protoreflect.FullName]bool{})
	if method.stream == streamList {
		response = b.checkItemBlobs(method, response)
	}
	for _, path := range append(append([]blobPath(nil), request...), response...) {
		if path.problem != "" {
			b.problemf("%s: %s", where, path.problem)
		}
	}
	want := map[streamShape][2]int{streamNone: {0, 0}, streamUpload: {1, 0}, streamDownload: {0, 1}, streamList: {0, 0}}[method.stream]
	if len(request) != want[0] || len(response) != want[1] {
		b.problemf("%s has %d blob fields in its request and %d in its response; a unary RPC has none, a list "+
			"stream none outside its lists' items, and a blob stream exactly one, in the direction it streams",
			where, len(request), len(response))
	}
	b.checkLists(method)
}

func (b *builder) checkItemBlobs(method *rpcMethod, paths []blobPath) []blobPath {
	where := string(method.desc.FullName())
	others := paths
	for _, list := range listPaths(method.desc.Output(), nil, map[protoreflect.FullName]bool{}) {
		if list.problem != "" {
			continue
		}
		var outside []blobPath
		for _, path := range others {
			if !hasFieldPrefix(path.fields, list.fields) {
				outside = append(outside, path)
			}
		}
		if len(outside) == len(others) {
			continue
		}
		others = outside
		field := list.fields[len(list.fields)-1]
		found := blobPaths(field.Message(), nil, map[protoreflect.FullName]bool{})
		for _, path := range found {
			if path.problem != "" {
				b.problemf("%s: %s", where, path.problem)
			}
		}
		if len(found) != 1 {
			b.problemf("%s: the items of %s carry %d blob fields; an item carries at most one", where, field.FullName(), len(found))
		}
		method.itemBlobs = true
	}
	if method.itemBlobs && method.class != storagev1.CallBulk {
		b.problemf("%s streams blobs in its lists' items, but the method catalog gives class %s rather than bulk",
			where, method.class)
	}
	return others
}

func hasFieldPrefix(path, prefix []protoreflect.FieldDescriptor) bool {
	if len(path) <= len(prefix) {
		return false
	}
	for index, field := range prefix {
		if path[index].FullName() != field.FullName() {
			return false
		}
	}
	return true
}

func (b *builder) checkLists(method *rpcMethod) {
	where := string(method.desc.FullName())
	if found := topLevelLists(listPaths(method.desc.Input(), nil, map[protoreflect.FullName]bool{})); len(found) > 0 {
		b.problemf("%s marks request field %s as a list, which only a response streams", where, found[0].FullName())
	}
	lists := listPaths(method.desc.Output(), nil, map[protoreflect.FullName]bool{})
	if method.stream != streamList {
		if found := topLevelLists(lists); len(found) > 0 {
			b.problemf("%s marks %s as a list, but only a server-streaming read streams a list", where, found[0].FullName())
		}
		return
	}
	for _, list := range lists {
		if list.problem != "" {
			b.problemf("%s: %s", where, list.problem)
		}
	}
}

type blobPath struct {
	fields  []protoreflect.FieldDescriptor
	problem string
}

func blobPaths(message protoreflect.MessageDescriptor, prefix []protoreflect.FieldDescriptor,
	visiting map[protoreflect.FullName]bool) []blobPath {
	if visiting[message.FullName()] {
		return nil
	}
	visiting[message.FullName()] = true
	defer delete(visiting, message.FullName())
	var paths []blobPath
	for index := 0; index < message.Fields().Len(); index++ {
		field := message.Fields().Get(index)
		path := append(append([]protoreflect.FieldDescriptor(nil), prefix...), field)
		if blobField(field) {
			found := blobPath{fields: path}
			if field.Kind() != protoreflect.BytesKind || field.IsList() || field.IsMap() || field.ContainingOneof() != nil {
				found.problem = fmt.Sprintf("blob field %s must be a singular bytes field outside any oneof", field.FullName())
			}
			paths = append(paths, found)
			continue
		}
		nested := field.Message()
		if field.IsMap() {
			nested = field.MapValue().Message()
		}
		if nested == nil {
			continue
		}
		for _, inner := range blobPaths(nested, path, visiting) {
			if inner.problem == "" && (field.IsList() || field.IsMap() || field.ContainingOneof() != nil) {
				inner.problem = fmt.Sprintf("blob field %s is inside list, map or oneof field %s",
					inner.fields[len(inner.fields)-1].FullName(), field.FullName())
			}
			paths = append(paths, inner)
		}
	}
	return paths
}

func (b *builder) bindParams(method *rpcMethod) bool {
	params := method.sig.Params()
	if params.Len() == 0 || !isContext(params.At(0).Type()) {
		b.problemf("method %s does not take a context.Context first", method.name)
		return false
	}
	request := method.desc.Input()
	if params.Len() == 2 {
		param := params.At(1)
		if named := b.contractRecord(param.Type()); named != nil && named.Obj().Name() == string(request.Name()) {
			if param.Name() == "" || param.Name() == "_" {
				b.problemf("method %s has an unnamed parameter 1", method.name)
				return false
			}
			rec := b.record(named.Obj().Name(), request.FullName())
			if rec == nil {
				return false
			}
			method.request = rec
			method.params = []*binding{{
				goName: param.Name(), goType: param.Type(),
				conv: &conversion{kind: convRecord, goType: param.Type(), record: rec},
			}}
			return true
		}
	}
	claimed := map[protoreflect.FieldNumber]bool{}
	for index := 1; index < params.Len(); index++ {
		param := params.At(index)
		if param.Name() == "" || param.Name() == "_" {
			b.problemf("method %s has an unnamed parameter %d", method.name, index)
			continue
		}
		field := b.fieldFor(request, param.Name())
		if field == nil {
			b.problemf("parameter %s of %s has no field in %s", param.Name(), method.name, request.Name())
			continue
		}
		if claimed[field.Number()] {
			b.problemf("parameter %s of %s maps to request field %s, which another parameter already carries",
				param.Name(), method.name, field.FullName())
			continue
		}
		claimed[field.Number()] = true
		conv, err := b.classify(param.Type(), field)
		if err != nil {
			b.problemf("parameter %s of %s: %v", param.Name(), method.name, err)
			continue
		}
		bound := &binding{goName: param.Name(), goType: param.Type(), field: field, conv: conv, since: fieldSince(field)}
		if libraryField(field) {
			b.problemf("request field %s cannot be a library field", field.FullName())
		}
		if bound.since != 0 && (bound.since <= method.since || bound.since > b.revision) {
			b.problemf("request field %s has since %d; it must be after the RPC's revision %d and at most %d",
				field.FullName(), bound.since, method.since, b.revision)
		}
		if bound.since != 0 && method.kind == storagev1.MethodWrite {
			b.problemf("request field %s of write %s cannot declare since", field.FullName(), method.name)
		}
		method.params = append(method.params, bound)
	}
	for index := 0; index < request.Fields().Len(); index++ {
		if field := request.Fields().Get(index); !claimed[field.Number()] {
			b.problemf("request field %s has no parameter in method %s", field.FullName(), method.name)
		}
	}
	return true
}

func (b *builder) bindResults(method *rpcMethod) bool {
	results := method.sig.Results()
	if results.Len() == 0 || !isError(results.At(results.Len()-1).Type()) {
		b.problemf("method %s does not return an error last", method.name)
		return false
	}
	var responseFields []protoreflect.FieldDescriptor
	response := method.desc.Output()
	for index := 0; index < response.Fields().Len(); index++ {
		field := response.Fields().Get(index)
		if fieldSince(field) != 0 {
			b.problemf("response field %s cannot declare since", field.FullName())
		}
		switch {
		case libraryField(field) && writeBackField(field):
			b.problemf("response field %s cannot be both a library and a write-back field", field.FullName())
		case libraryField(field):
			method.library = append(method.library, field)
		case writeBackField(field):
			b.bindWriteBack(method, field)
		default:
			responseFields = append(responseFields, field)
		}
	}
	sort.Slice(responseFields, func(i, j int) bool { return responseFields[i].Number() < responseFields[j].Number() })
	if len(responseFields) != results.Len()-1 {
		b.problemf("method %s returns %d values but %s has %d fields", method.name, results.Len()-1, response.Name(), len(responseFields))
		return false
	}
	for index, field := range responseFields {
		result := results.At(index)
		conv, err := b.classify(result.Type(), field)
		if err != nil {
			b.problemf("result %d of %s: %v", index, method.name, err)
			continue
		}
		method.results = append(method.results, &binding{goName: fmt.Sprintf("r%d", index), goType: result.Type(), field: field, conv: conv})
	}
	return true
}

func (b *builder) bindWriteBack(method *rpcMethod, field protoreflect.FieldDescriptor) {
	if method.kind != storagev1.MethodWrite {
		b.problemf("response field %s writes back, but %s is not a write", field.FullName(), method.name)
		return
	}
	for _, param := range method.params {
		if param.field == nil || param.field.Name() != field.Name() {
			continue
		}
		conv, err := b.classify(param.goType, field)
		if err != nil || conv.kind != convRecordPointer || param.conv.kind != convRecordPointer {
			b.problemf("response field %s writes back parameter %s of %s, which is not a pointer to the record it carries",
				field.FullName(), param.goName, method.name)
			return
		}
		method.writeBacks = append(method.writeBacks, &writeBack{param: param, field: field, conv: conv})
		return
	}
	b.problemf("response field %s writes back, but %s has no request parameter %s", field.FullName(), method.name, field.Name())
}

func (b *builder) fieldFor(message protoreflect.MessageDescriptor, goName string) protoreflect.FieldDescriptor {
	var byName protoreflect.FieldDescriptor
	for index := 0; index < message.Fields().Len(); index++ {
		field := message.Fields().Get(index)
		if explicit := fieldGoName(field); explicit != "" {
			if explicit == goName {
				return field
			}
			continue
		}
		if string(field.Name()) == snakeCase(goName) {
			byName = field
		}
	}
	return byName
}

func (b *builder) record(name string, wireName protoreflect.FullName) *record {
	if existing, ok := b.records[name]; ok {
		return existing
	}
	message, ok := b.messages[wireName]
	if !ok {
		b.problemf("record %s has no wire message %s", name, wireName)
		return nil
	}
	if wireOnly(message) {
		b.problemf("record %s maps to wire_only message %s", name, wireName)
		return nil
	}
	object, ok := b.contract.Scope().Lookup(name).(*types.TypeName)
	if !ok {
		b.problemf("wire message %s has no Go contract record", wireName)
		return nil
	}
	named, ok := object.Type().(*types.Named)
	if !ok {
		b.problemf("wire message %s maps to %s, which is not a named type", wireName, name)
		return nil
	}
	structType, ok := named.Underlying().(*types.Struct)
	if !ok {
		b.problemf("wire message %s maps to %s, which is not a struct", wireName, name)
		return nil
	}
	rec := &record{name: name, goType: named, desc: message}
	b.records[name] = rec
	claimed := map[protoreflect.FieldNumber]bool{}
	for index := 0; index < structType.NumFields(); index++ {
		goField := structType.Field(index)
		if !goField.Exported() || (goField.Embedded() && b.contractRecord(goField.Type()) == nil) {
			b.problemf("field %s.%s cannot cross the wire: only exported fields, and embedded contract records, can",
				name, goField.Name())
			continue
		}
		field := b.fieldFor(message, goField.Name())
		if field == nil {
			b.problemf("field %s.%s (json %q) has no field in wire message %s",
				name, goField.Name(), jsonTag(structType.Tag(index)), message.Name())
			continue
		}
		if claimed[field.Number()] {
			b.problemf("field %s.%s maps to wire field %s, which another field already carries", name, goField.Name(), field.FullName())
			continue
		}
		claimed[field.Number()] = true
		if fieldSince(field) != 0 || libraryField(field) {
			b.problemf("record field %s cannot declare since or library", field.FullName())
		}
		conv, err := b.classify(goField.Type(), field)
		if err != nil {
			b.problemf("field %s.%s: %v", name, goField.Name(), err)
			continue
		}
		rec.fields = append(rec.fields, &binding{goName: goField.Name(), goType: goField.Type(), field: field, conv: conv})
	}
	for index := 0; index < message.Fields().Len(); index++ {
		if field := message.Fields().Get(index); !claimed[field.Number()] {
			b.problemf("wire field %s has no field in Go record %s", field.FullName(), name)
		}
	}
	return rec
}

func jsonTag(tag string) string {
	value, ok := lookupTag(tag, "json")
	if !ok {
		return ""
	}
	return value
}

func lookupTag(tag, key string) (string, bool) {
	for part := range strings.FieldsSeq(tag) {
		name, value, ok := strings.Cut(part, ":")
		if ok && name == key {
			return strings.Trim(value, `"`), true
		}
	}
	return "", false
}

func isContext(t types.Type) bool {
	named, ok := t.(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context" && named.Obj().Name() == "Context"
}

func isError(t types.Type) bool {
	return types.Identical(t, types.Universe.Lookup("error").Type())
}

func snakeCase(name string) string {
	runes := []rune(name)
	var builder strings.Builder
	for index, r := range runes {
		if unicode.IsUpper(r) {
			if index > 0 {
				previous := runes[index-1]
				nextLower := index+1 < len(runes) && unicode.IsLower(runes[index+1])
				if unicode.IsLower(previous) || unicode.IsDigit(previous) || (unicode.IsUpper(previous) && nextLower) {
					builder.WriteByte('_')
				}
			}
			builder.WriteRune(unicode.ToLower(r))
			continue
		}
		builder.WriteRune(r)
	}
	return builder.String()
}
