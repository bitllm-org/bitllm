package aci

// DefaultPolicy is the set of TEE builds this release trusts.
//
// Accept lists builds a release has reviewed: each is a build of
// Dstack-TEE/private-ai-gateway on a dstack OS image, as served by
// tee.redpill.ai. Read a build's compose (the report's app_compose) and commit
// before adding it. Copy the app id and key provider from its report's event
// log: what an entry leaves out is
// not checked.
//
// Apps lets Phala roll out a new gateway build without a bitllm release: a
// build of its gateway app on a listed OS image, under its KMS, is accepted
// while the app's contract lists the compose hash (Chain). Such a
// build is marked TrustOnchain until a release reviews it and adds it to
// Accept. A new OS image still needs a release.
var DefaultPolicy = Policy{Apps: phalaApps, Chain: DefaultChain, Accept: []Measurements{
	{
		Name:        "private-ai-gateway 9f3e693 on dstack-0.5.12 (tee.redpill.ai, 2026-11-25)",
		MRTD:        "7fe60787222bd394cb516abca2435f22f035ab2cc9c0a4b4b3b148e46297f3d931a237b72f359052c6e657d8c1409173",
		RTMR1:       "4ae609807c765916a31d724786ed74bcb97e168a9d937b04936aeef2015c907eba5ac352c6bcd749c246fd62ffb659ec",
		RTMR2:       "764489f277a8540189761e72b4238ba36d4d647e11bd958d8ab5522af2a4867b0ff63e06b0c4967f1857236244040a5d",
		ComposeHash: "f7136328f40a78a102ecebf9ccdbfd5cdf7f446fb42ddfe0b41e3dc8ddd7ace1",
		AppID:       phalaBaseApp,
		KeyProvider: kmsProvider(phalaBaseKMS),
	},
	{
		Name:        "private-ai-gateway 65ee9f2 on dstack-0.5.15 (tee.redpill.ai, 2026-12-01)",
		MRTD:        "20038376b145055508e1a8538a864857e8180f989ea8aac4954d432c494872aa48e6946b381fe6bb28d8b9e703ed65d3",
		RTMR1:       "786417fa26b5d90d1289025506055e511ff09fd608f4727bb3cf159279a52af23117b6248024d0b186aceabebf6f86ec",
		RTMR2:       "255b32bf5ea23ac7f1d2b94926a500abb532d6f640d26dd5c07eff7011bac2f271420a433a4c0041cad889009296ffae",
		ComposeHash: "e5b009c0d5c3dd7bb543d890b935463f49d892deadc6bda341c80ba9e1ae2e08",
		AppID:       phalaBaseApp,
		KeyProvider: kmsProvider(phalaBaseKMS),
	},
	{
		Name:        "private-ai-gateway 9bbd127 on dstack-0.5.15 (tee.redpill.ai, 2026-12-02)",
		MRTD:        "20038376b145055508e1a8538a864857e8180f989ea8aac4954d432c494872aa48e6946b381fe6bb28d8b9e703ed65d3",
		RTMR1:       "786417fa26b5d90d1289025506055e511ff09fd608f4727bb3cf159279a52af23117b6248024d0b186aceabebf6f86ec",
		RTMR2:       "255b32bf5ea23ac7f1d2b94926a500abb532d6f640d26dd5c07eff7011bac2f271420a433a4c0041cad889009296ffae",
		ComposeHash: "e9d893dc8e30a91fab7bda1563419301fe625b85309f34c1ee4363c100c99ace",
		AppID:       phalaBaseApp,
		KeyProvider: kmsProvider(phalaBaseKMS),
	},
	{
		Name:        "private-ai-gateway be2eb41 on dstack-0.5.15 (tee.redpill.ai, 2026-12-08)",
		MRTD:        "20038376b145055508e1a8538a864857e8180f989ea8aac4954d432c494872aa48e6946b381fe6bb28d8b9e703ed65d3",
		RTMR1:       "786417fa26b5d90d1289025506055e511ff09fd608f4727bb3cf159279a52af23117b6248024d0b186aceabebf6f86ec",
		RTMR2:       "255b32bf5ea23ac7f1d2b94926a500abb532d6f640d26dd5c07eff7011bac2f271420a433a4c0041cad889009296ffae",
		ComposeHash: "86024c7ab23ad594a0dd03dbb89868e028b048f6819f6863c03c7f15acefacc1",
		AppID:       phalaBaseApp,
		KeyProvider: kmsProvider(phalaBaseKMS),
	},
	{
		// gateway-stable-2026-12-19: new app on the Ethereum KMS, new OS image.
		Name:        "private-ai-gateway a4b52d3 on dstack-0.6.7 (tee.redpill.ai, 2026-12-21)",
		MRTD:        "2a674327c50218dba880066b349b8d559d749ed68dce33fd651c184a877d084b07a9e583767a7ad5da13ed91deec2b70",
		RTMR1:       "21d36d7a206505748362d8d6621add7d1ffd286f9f0621a9186f78f4cf83d7534453349f8ba88e4855e43c083628c33a",
		RTMR2:       "d234c5ee806a40c0290470f72eba805ef56d002a03b671b663370d9567a4fde7e0e9b16860a12bf4c5bbafa75f5a85a6",
		ComposeHash: "13af36ec0cfa0862bed46d765e7a0a9e2a77e18e91f084922677b250cb146641",
		AppID:       phalaEthApp,
		KeyProvider: kmsProvider(phalaEthKMS),
	},
	{
		Name:        "private-ai-gateway 6f5a0d9 on dstack-0.6.7 (tee.redpill.ai, 2026-12-24)",
		MRTD:        "2a674327c50218dba880066b349b8d559d749ed68dce33fd651c184a877d084b07a9e583767a7ad5da13ed91deec2b70",
		RTMR1:       "21d36d7a206505748362d8d6621add7d1ffd286f9f0621a9186f78f4cf83d7534453349f8ba88e4855e43c083628c33a",
		RTMR2:       "d234c5ee806a40c0290470f72eba805ef56d002a03b671b663370d9567a4fde7e0e9b16860a12bf4c5bbafa75f5a85a6",
		ComposeHash: "9eb88e1681f6e177beb1fb61835f5d1bc4511970f5450798902df42082e057c6",
	},
}}

// Phala's RedPill gateway app contracts. The Base one served until
// gateway-stable-2026-12-19 (rolled out 2026-12-21 05:00Z) moved the gateway
// to a new app on the dstack KMS on Ethereum mainnet, owned by the same
// gateway Safe; the Base one stays for Phala's rollback window.
const (
	phalaBaseApp = "89c51ab856bee41efe78c40309a4deb277a02a0f" // Base, chain 8453
	phalaEthApp  = "6d86f66284694c6aa0db98edcf538248aeb3f10f" // Ethereum, chain 1

	// The KMS each app gets its keys from.
	phalaBaseKMS = "3059301306072a8648ce3d020106082a8648ce3d030107034200048bf84f52911056474c207cb50b4e8010d984f8975ea57b8f0c8b17502181c283e93a68a9864ad19f629508cc699f125be3871ec2e26ab0597e5bca4e29b7425f"
	phalaEthKMS  = "3059301306072a8648ce3d020106082a8648ce3d03010703420004ea1c6e8bc884ba04d64ca8ffe6ceb7d9e23d8e85fb261f31e31dd60bde7a28181ce327c6989d3263a2ca9abbe81dfa218dd7027df22eab479176396b0f4c637e"
)

// kmsProvider is the key-provider event of a TEE that got its keys from the KMS
// with this public key.
func kmsProvider(id string) string { return `{"name":"kms","id":"` + id + `"}` }

// phalaApps is Phala's RedPill gateway (tee.redpill.ai, inference.phala.com,
// api.redpill.ai): its app contracts and KMS, as its releases at
// github.com/Dstack-TEE/private-ai-gateway/releases publish them
// (measurements.json).
var phalaApps = []App{{
	Name:  "Phala private-ai-gateway",
	AppID: phalaBaseApp,
	KMS:   phalaBaseKMS,
	OS: []OSImage{{
		Name:  "dstack-0.5.15",
		MRTD:  "20038376b145055508e1a8538a864857e8180f989ea8aac4954d432c494872aa48e6946b381fe6bb28d8b9e703ed65d3",
		RTMR1: "786417fa26b5d90d1289025506055e511ff09fd608f4727bb3cf159279a52af23117b6248024d0b186aceabebf6f86ec",
		RTMR2: "255b32bf5ea23ac7f1d2b94926a500abb532d6f640d26dd5c07eff7011bac2f271420a433a4c0041cad889009296ffae",
	}},
}, {
	Name:  "Phala private-ai-gateway (Ethereum)",
	AppID: phalaEthApp,
	KMS:   phalaEthKMS,
	OS: []OSImage{{
		Name:  "dstack-0.6.7",
		MRTD:  "2a674327c50218dba880066b349b8d559d749ed68dce33fd651c184a877d084b07a9e583767a7ad5da13ed91deec2b70",
		RTMR1: "21d36d7a206505748362d8d6621add7d1ffd286f9f0621a9186f78f4cf83d7534453349f8ba88e4855e43c083628c33a",
		RTMR2: "d234c5ee806a40c0290470f72eba805ef56d002a03b671b663370d9567a4fde7e0e9b16860a12bf4c5bbafa75f5a85a6",
	}},
}}
