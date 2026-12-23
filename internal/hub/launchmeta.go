package hub

// launchValueFormat は起動オプションの値を Discord 本文へ整形する種別。
type launchValueFormat int

const (
	// launchValueAuto は表にないキーなど、値の型から整形方法を決める項目。
	launchValueAuto launchValueFormat = iota
	launchValueString
	launchValueBool
	launchValueInt
	launchValueMemMiB
	launchValueList
	launchValueURLList
)

// launchFieldMeta は起動オプション 1 項目のメタデータ。承認詳細と
// Discord の表示定義はこの表から導く。
type launchFieldMeta struct {
	key         string
	value       func(launchRequest) any
	label       string
	notifyOrder int
	zero        string
	format      launchValueFormat
}

// launchFieldMetas は起動オプション 14 項目の定義。notifyOrder は非起動
// キー (repo / session_name / session_id / note) を含めた全体の表示順。
var launchFieldMetas = []launchFieldMeta{
	{
		key: "urls", value: func(r launchRequest) any { return r.URLs },
		label: "リポジトリ", notifyOrder: 1, zero: "", format: launchValueURLList,
	},
	{
		key: "agent", value: func(r launchRequest) any { return r.Agent },
		label: "エージェント", notifyOrder: 5, zero: "既定 (opencode)", format: launchValueString,
	},
	{
		key: "remote", value: func(r launchRequest) any { return r.Remote },
		label: "リモートログイン", notifyOrder: 6, zero: "", format: launchValueBool,
	},
	{
		key: "branch", value: func(r launchRequest) any { return r.Branch },
		label: "ブランチ", notifyOrder: 8, zero: "既定ブランチ", format: launchValueString,
	},
	{
		key: "image", value: func(r launchRequest) any { return r.Image },
		label: "イメージ", notifyOrder: 7, zero: "既定", format: launchValueString,
	},
	{
		key: "cpus", value: func(r launchRequest) any { return r.CPUs },
		label: "CPU", notifyOrder: 9, zero: "既定", format: launchValueInt,
	},
	{
		key: "mem_mib", value: func(r launchRequest) any { return r.MemMiB },
		label: "メモリ", notifyOrder: 10, zero: "既定", format: launchValueMemMiB,
	},
	{
		key: "tools", value: func(r launchRequest) any { return r.Tools },
		label: "外部ツール", notifyOrder: 11, zero: "既定", format: launchValueString,
	},
	{
		key: "with_tools", value: func(r launchRequest) any { return r.WithTools },
		label: "追加するツール", notifyOrder: 12, zero: "なし", format: launchValueList,
	},
	{
		key: "without_tools", value: func(r launchRequest) any { return r.WithoutTools },
		label: "除外するツール", notifyOrder: 13, zero: "なし", format: launchValueList,
	},
	{
		key: "allow", value: func(r launchRequest) any { return r.Allow },
		label: "許可ドメイン", notifyOrder: 14, zero: "なし", format: launchValueList,
	},
	{
		key: "local_head", value: func(r launchRequest) any { return r.LocalHead },
		label: "ローカル HEAD", notifyOrder: 15, zero: "", format: launchValueBool,
	},
	{
		key: "nested_virt", value: func(r launchRequest) any { return r.NestedVirt },
		label: "Nested Virtualization", notifyOrder: 16, zero: "", format: launchValueBool,
	},
	{
		key: "pr_approval_off", value: func(r launchRequest) any { return r.PRApprovalOff },
		label: "PR 承認の省略", notifyOrder: 17, zero: "", format: launchValueBool,
	},
}
