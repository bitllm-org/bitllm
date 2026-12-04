package aci

// DefaultPolicy is the set of TEE builds this release trusts. Each entry is a
// build of Dstack-TEE/private-ai-gateway on a dstack OS image, as served by
// tee.redpill.ai. A new build there is refused until a release adds it here:
// read its compose (the report's app_compose) and commit before adding.
var DefaultPolicy = Policy{Accept: []Measurements{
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
}}
