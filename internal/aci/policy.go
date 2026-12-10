package aci

// DefaultPolicy is the set of TEE builds this release trusts.
//
// Accept lists builds a release has reviewed: each is a build of
// Dstack-TEE/private-ai-gateway on a dstack OS image, as served by
// tee.redpill.ai. Read a build's compose (the report's app_compose) and commit
// before adding it.
//
// Apps lets Phala roll out a new gateway build without a bitllm release: a
// build of its gateway app on a listed OS image, under its KMS, is accepted
// while the app's contract on Base lists the compose hash (Chain). Such a
// build is marked TrustOnchain until a release reviews it and adds it to
// Accept. A new OS image still needs a release.
var DefaultPolicy = Policy{Apps: phalaApps, Chain: DefaultChain, Accept: []Measurements{
	{
		Name:        "private-ai-gateway 9f3e693 on dstack-0.5.12 (tee.redpill.ai, 2026-11-25)",
		MRTD:        "7fe60787222bd394cb516abca2435f22f035ab2cc9c0a4b4b3b148e46297f3d931a237b72f359052c6e657d8c1409173",
		RTMR1:       "4ae609807c765916a31d724786ed74bcb97e168a9d937b04936aeef2015c907eba5ac352c6bcd749c246fd62ffb659ec",
		RTMR2:       "764489f277a8540189761e72b4238ba36d4d647e11bd958d8ab5522af2a4867b0ff63e06b0c4967f1857236244040a5d",
		ComposeHash: "f7136328f40a78a102ecebf9ccdbfd5cdf7f446fb42ddfe0b41e3dc8ddd7ace1",
	},
	{
		Name:        "private-ai-gateway 65ee9f2 on dstack-0.5.15 (tee.redpill.ai, 2026-12-01)",
		MRTD:        "20038376b145055508e1a8538a864857e8180f989ea8aac4954d432c494872aa48e6946b381fe6bb28d8b9e703ed65d3",
		RTMR1:       "786417fa26b5d90d1289025506055e511ff09fd608f4727bb3cf159279a52af23117b6248024d0b186aceabebf6f86ec",
		RTMR2:       "255b32bf5ea23ac7f1d2b94926a500abb532d6f640d26dd5c07eff7011bac2f271420a433a4c0041cad889009296ffae",
		ComposeHash: "e5b009c0d5c3dd7bb543d890b935463f49d892deadc6bda341c80ba9e1ae2e08",
	},
	{
		Name:        "private-ai-gateway 9bbd127 on dstack-0.5.15 (tee.redpill.ai, 2026-12-02)",
		MRTD:        "20038376b145055508e1a8538a864857e8180f989ea8aac4954d432c494872aa48e6946b381fe6bb28d8b9e703ed65d3",
		RTMR1:       "786417fa26b5d90d1289025506055e511ff09fd608f4727bb3cf159279a52af23117b6248024d0b186aceabebf6f86ec",
		RTMR2:       "255b32bf5ea23ac7f1d2b94926a500abb532d6f640d26dd5c07eff7011bac2f271420a433a4c0041cad889009296ffae",
		ComposeHash: "e9d893dc8e30a91fab7bda1563419301fe625b85309f34c1ee4363c100c99ace",
	},
	{
		Name:        "private-ai-gateway be2eb41 on dstack-0.5.15 (tee.redpill.ai, 2026-12-08)",
		MRTD:        "20038376b145055508e1a8538a864857e8180f989ea8aac4954d432c494872aa48e6946b381fe6bb28d8b9e703ed65d3",
		RTMR1:       "786417fa26b5d90d1289025506055e511ff09fd608f4727bb3cf159279a52af23117b6248024d0b186aceabebf6f86ec",
		RTMR2:       "255b32bf5ea23ac7f1d2b94926a500abb532d6f640d26dd5c07eff7011bac2f271420a433a4c0041cad889009296ffae",
		ComposeHash: "86024c7ab23ad594a0dd03dbb89868e028b048f6819f6863c03c7f15acefacc1",
	},
}}

// phalaApps is Phala's RedPill gateway (tee.redpill.ai, inference.phala.com,
// api.redpill.ai): app contract on Base (chain 8453) and the Phala KMS, as its
// releases at github.com/Dstack-TEE/private-ai-gateway/releases publish them.
var phalaApps = []App{{
	Name:  "Phala private-ai-gateway",
	AppID: "89c51ab856bee41efe78c40309a4deb277a02a0f",
	KMS:   "3059301306072a8648ce3d020106082a8648ce3d030107034200048bf84f52911056474c207cb50b4e8010d984f8975ea57b8f0c8b17502181c283e93a68a9864ad19f629508cc699f125be3871ec2e26ab0597e5bca4e29b7425f",
	OS: []OSImage{{
		Name:  "dstack-0.5.15",
		MRTD:  "20038376b145055508e1a8538a864857e8180f989ea8aac4954d432c494872aa48e6946b381fe6bb28d8b9e703ed65d3",
		RTMR1: "786417fa26b5d90d1289025506055e511ff09fd608f4727bb3cf159279a52af23117b6248024d0b186aceabebf6f86ec",
		RTMR2: "255b32bf5ea23ac7f1d2b94926a500abb532d6f640d26dd5c07eff7011bac2f271420a433a4c0041cad889009296ffae",
	}},
}}
