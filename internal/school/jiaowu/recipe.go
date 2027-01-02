package jiaowu

import (
	"bytes"
	"embed"
	"fmt"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"io/fs"
	"nongyu-backend-plus/internal/school"
	"path/filepath"
	"sort"
	"strings"
)

// pageRecipe 是某一 dataType 的取数说明。
//
// path 为空表示现有契约没有给出「不依赖用户输入」的完整路径。
// 这种类型不编地址：教室/教师查询要姓名或编号，编一个会变成假路径。
type pageRecipe struct {
	path   string
	parser string
	// needs 说明「为什么没有 path」：缺哪个入参客户端得自己填。
	// 非空时响应会把 req 一并下发，客户端据此知道该问用户要什么，
	// 而不是拿到空 address 后无从下手。
	needs string
	// basePath 是缺入参时仍可用的「骨架路径」（不带 query），供客户端自己拼。
	basePath string
}

// AccessMode 是这一次取数该用哪种地址形态。
//
// 判定方是**客户端**，不是后端：教务站只在校内网可达，而「学生此刻在校内还是校外」
// 只有客户端知道。后端出口在校内也推不出学生位置。
type AccessMode string

const (
	// AccessDirect 走 https://jiaowu.sicau.edu.cn 直连，只在校内可达。
	AccessDirect AccessMode = "direct"
	// AccessVPN 走 https://webvpn.sicau.edu.cn 编码地址，校外可达。
	AccessVPN AccessMode = "vpn"
)

// HeaderCampusNetwork 是客户端声明「能不能直连校园网」的请求头。
//
// 取值：direct / campus / 1 / true 表示校内（走直连）；
// vpn / 0 / false 表示校外（走编码地址）。大小写不敏感，两侧空白忽略。
// 头缺失或取值无法识别时回落到 AccessVPN：PRD 的前提是「离校后必须经网关」，
// 校外是常见情形，按校外处理不会让常见用户拿到一个必然失败的地址。
const HeaderCampusNetwork = "X-Nongyu-Campus-Network"

// AccessModeFromHeader 把请求头翻译成地址形态。
//
// 返回 ok=false 表示「没声明或声明不可识别」，调用方应使用回落值而不是猜。
func AccessModeFromHeader(raw string) (AccessMode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "direct", "campus", "intranet", "1", "true":
		return AccessDirect, true
	case "vpn", "webvpn", "0", "false":
		return AccessVPN, true
	default:
		return "", false
	}
}

// accessModeOf 返回本次应使用的形态：头能识别就用它，否则回落 vpn。
func accessModeOf(raw string) AccessMode {
	if mode, ok := AccessModeFromHeader(raw); ok {
		return mode
	}
	return AccessVPN
}

// pageRecipes 的 path 只抄已写明的契约，不补未确认的 query。
//
// 培养方案只给第一跳 jjihua.asp?title_id1=1。后续页的隐藏域不能做成静态常量，
// 这里不编。来源：docs/tech/课程表与成绩查询可重写契约清单.md 与
// docs/tech/解析器施工级补充-4个待定解析器.md。
var pageRecipes = map[DataType]pageRecipe{
	DataTypeCourse:         {path: "/xuesheng/gongxuan/gongxuan/kbbanji.asp?title_id1=4", parser: "jiaowu-course-v1"},
	DataTypeScore:          {path: "/xuesheng/chengji/chengji/sear_ch_all.asp", parser: "jiaowu-score-v1"},
	DataTypeExam:           {path: "/xuesheng/kao/kao/xuesheng.asp?title_id1=01", parser: "jiaowu-exam-v1"},
	DataTypeProgress:       {path: "/xuesheng/chengji/xdjd/xuefen_2023.asp?title_id1=1", parser: "jiaowu-progress-v1"},
	DataTypeRank:           {path: "/xuesheng/chengji/chengji/zytongbf.asp", parser: "jiaowu-rank-v1"},
	DataTypePlan:           {path: "/xuesheng/jihua/jihua/jjihua.asp?title_id1=1", parser: "jiaowu-plan-v1"},
	DataTypePersonal:       {path: "/xuesheng/dangan/banji/bjiben.asp", parser: "jiaowu-personal-v1"},
	DataTypeNotice:         {path: "/web/web/web/index.asp", parser: "jiaowu-notice-v1"},
	DataTypeTeachingNotice: {path: "/web/web/web/index.asp", parser: "jiaowu-teaching-notice-v1"},
	DataTypeCompetition:    {path: "/web/web/web/index.asp", parser: "jiaowu-competition-v1"},
	DataTypeKaike:          {path: "/xuesheng/gongxuan/gongxuan/kai.asp", parser: "jiaowu-kaike-v1"},

	DataTypeScoreValidCredit:  {path: "/xuesheng/chengji/chengji/sear_ch_xf.asp", parser: "jiaowu-score-valid-credit-v1"},
	DataTypeScoreInnovation:   {path: "/xuesheng/chengji/chengji/shsj_cj.asp", parser: "jiaowu-score-innovation-v1"},
	DataTypeScorePersonal:     {path: "/xuesheng/chengji/chengji/bchengjike.asp", parser: "jiaowu-score-personal-v1"},
	DataTypeRankAll:           {path: "/xuesheng/chengji/chengji/zytongall.asp", parser: "jiaowu-rank-all-v1"},
	DataTypeRankFirstRequired: {path: "/xuesheng/chengji/chengji/zytong_cx.asp", parser: "jiaowu-rank-first-required-v1"},
	DataTypeClassroomInfo: {
		parser:   "jiaowu-classroom-info-v1",
		needs:    "教室名关键词（bj）",
		basePath: "/web/web/js_kb_cha/jshi_new.asp",
	},
	DataTypeTeacherInfo: {
		parser:   "jiaowu-teacher-info-v1",
		needs:    "教师编号（xingming，非姓名）",
		basePath: "/xuesheng/gongxuan/gongxuan/jiaoshishow.asp?title_id1=2",
	},
	DataTypeTeacherCourse: {
		parser:   "jiaowu-teacher-course-v1",
		needs:    "教师姓名（xm，GBK 编码）——先查 jiaoshi_new.asp 拿 bianhao，再查 jiaoshikb_new.asp",
		basePath: "/web/web/lanmu/jiaoshi_new.asp",
	},
	DataTypeClassroomCourse: {
		parser:   "jiaowu-classroom-course-v1",
		needs:    "教室名（bj）——先查 jshi_new.asp 拿 bianhao，再查 kbjshi_new.asp",
		basePath: "/web/web/js_kb_cha/jshi_new.asp",
	},

	DataTypeEvaluation: {
		path:   "/xuesheng/pj/pj/index.asp",
		parser: "jiaowu-evaluation-v1",
	},

	DataTypeEvaluationSubmit: {
		parser:   "jiaowu-evaluation-submit-v1",
		needs:    "课程编号（bh）、教师姓名（jshi，GBK 编码）、课程名（kc，GBK 编码）——取自评教列表页的『我要评教』链接",
		basePath: "/xuesheng/pj/pj/baojia.asp",
	},

	// —— 选课 / 退课（2027-01-01 实测，见 docs/tech/实测-教务选退课页面契约.md）——
	//
	// 开课目录(预选)/分类页/课程列表：页面里的 kai / temp / bianhao 操作 token
	// 每次请求都会变，因此这些类型 ttlNone、只给配方不回填（见 types.go 说明）。
	DataTypeKaikeYuxuan: {
		path:   "/xuesheng/gongxuan/gongxuan/kaike_yuxuan.asp?title_id1=1",
		parser: "jiaowu-kaike-yuxuan-v1",
	},
	DataTypeKaikeCategories: {
		path:   "/xuesheng/gongxuan/gongxuan/kai.asp?title_id1=2",
		parser: "jiaowu-kaike-categories-v1",
	},
	DataTypeKaikeSelect: {
		parser:   "jiaowu-kaike-select-v1",
		needs:    "kai 与 temp（取自开课目录(选课)分类页每条链接）；可选 y（页码，从 1 起）与 p（每页条数，默认 20，实测 p=500 可一次取 500 条）",
		basePath: "/xuesheng/gongxuan/gongxuan/kaike.asp?title_id1=2",
	},
	// 选课情况(退课)：回填 + 缓存（退课链接里的 id 是稳定的数字，不像选课 token 每次变）。
	DataTypeXuanKeShow: {
		path:   "/xuesheng/gongxuan/gongxuan/xuankeshow.asp?title_id1=3",
		parser: "jiaowu-xuankeshow-v1",
	},
	// 退课申请一览表：回填 + 缓存。
	DataTypeShenQingList: {
		path:   "/xuesheng/gongxuan/gongxuan/shenqinglist.asp?title_id1=8",
		parser: "jiaowu-shenqinglist-v1",
	},
	// 选课提交（写，不回填）：GET xuan_2018.asp?bianhao=<列表页行内【选课】链接的 bianhao>。
	DataTypeXuanKe: {
		parser:   "jiaowu-xuanke-v1",
		needs:    "bianhao（开课目录(选课)课程列表行内【选课】链接的 bianhao 参数；每次列表请求都会变，必须用刚取到的页面里的值）",
		basePath: "/xuesheng/gongxuan/gongxuan/xuan_2018.asp",
	},
	// 退课申请提交（写，不回填）：GET ce.asp?id=<选课情况(退课)行内退课链接的 id>。
	DataTypeTuiKe: {
		parser:   "jiaowu-tuike-v1",
		needs:    "id（选课情况(退课)行内退课链接的 id 参数）",
		basePath: "/xuesheng/gongxuan/gongxuan/ce.asp",
	},

	// —— 预选补充（2027-01-02 实测，见 docs/tech/实测-教务选退课页面契约.md §3）——
	//
	// 预选通常挂在「下一学期」：实测时当前学期是 2026-2027-1，预选在 2026-2027-2。
	// **不要把学期写死**：先读 xueqiList（xqzt.asp 学期列表，按学期倒序、当前学期行有
	// 「此学期已设置为当前状态」备注）算下一学期 = 当前学期行的上一行，再用 xueqiSwitch
	// 把会话切到它，然后取 kaike_yuxuan.asp（不切学期只会 alert「…未对你开通预选权限!」）；
	// 用完切回原当前学期（否则课表/选课等页也会按切换后的学期显示）。
	DataTypeXueqiList: {
		path:   "/jiaoshi/bangong/main/xqzt.asp",
		parser: "jiaowu-xueqi-list-v1",
	},
	DataTypeXueqiSwitch: {
		parser:   "jiaowu-xueqi-switch-v1",
		needs:    "xueqi（目标学期，取 xueqiList 页面算出的下一学期，不要写死）；拼在 basePath 后即可：&xueqi=<学期>",
		basePath: "/jiaoshi/bangong/main/xqzt.asp?dizhi=&title_id1=0",
	},
	// 预选提交（写）：GET xuan_yuxuan.asp?title_id1=1&bianhao=<列表【预选】链接的 token>。
	// 实测 bianhao 每次请求都变；成功页提示如「你成功预选了课程《…》（1.5学分）,开课课程性质为《…》…」。
	DataTypeXuanYuxuan: {
		parser:   "jiaowu-xuanyuxuan-v1",
		needs:    "bianhao（预选开课目录行内【预选】链接的 bianhao；每次列表请求都变，必须用刚取到的页面里的值）",
		basePath: "/xuesheng/gongxuan/gongxuan/xuan_yuxuan.asp?title_id1=1",
	},
	// 清空全部预选（写）：GET xuan_yuxuan_d.asp（页面 confirm「注意：清除后不可恢复，确定操作嘛？」）。
	DataTypeXuanYuxuanClear: {
		path:   "/xuesheng/gongxuan/gongxuan/xuan_yuxuan_d.asp",
		parser: "jiaowu-xuanyuxuan-clear-v1",
	},
	// 预选已选课程「点击确认选课」（写）：GET xuan_yuxuan_save.asp?bianhao=<token>&lb=<课程类别>。
	DataTypeXuanYuxuanSave: {
		parser:   "jiaowu-xuanyuxuan-save-v1",
		needs:    "bianhao 与 lb（页面『已预选如下课程』里「点击确认选课」链接的整段 query，如 bianhao=<token>&lb=通识选修）",
		basePath: "/xuesheng/gongxuan/gongxuan/xuan_yuxuan_save.asp",
	},
	// 选择是否订购教材（写）：GET xuankeshow.asp?title_id1=3&id=<教材订购 id>&jiaocai=<是|否>（jiaocai 要 GBK 编码）。
	// 页面每行 <form name="jcup" id="jcup<id>"> 里是 <select name="jiaocai" onchange="jcup<id>.submit()">（是/否）+ hidden id；
	// 实测 user 4 2026-2027-2：jiaocai=是 → 该行 select 选中 是；jiaocai=否 → 选中 否（= 退教材 / 不需要教材）。
	// 只传 id 不传 jiaocai 会把该行教材选择清空，别这么用；选课结束后该列退化成纯文本 是/否（不可选）。
	DataTypeJiaoCai: {
		parser:   "jiaowu-jiaocai-v1",
		needs:    "id（教材订购 id，schema 字段 textbookOrderId）+ jiaocai（字面值 是 或 否，URL 编码用 GBK：%CA%C7 / %B7%F1；否=退教材/不需要教材）",
		basePath: "/xuesheng/gongxuan/gongxuan/xuankeshow.asp?title_id1=3",
	},
}

// recipeResult 是 recipeOf 的输出。
type recipeResult struct {
	// Address 是完整可用的取数地址；缺入参时为空。
	Address string
	// Parser 是给客户端的解析器标识。
	Parser string
	// Needs 说明缺哪个入参（仅缺入参的类型有值）。
	Needs string
	// BasePath 是缺入参时可用的骨架路径（不含 query），供客户端自己拼。
	BasePath string
}

// recipeOf 按形态产出取数说明。
//
//   - AccessDirect：白名单 host 的直连地址；
//   - AccessVPN：同一个 host 经纯函数 Encode 产出的编码地址（网关形态）。
//
// 两种形态都从 school.Resolve 出发，不另写一套 host 常量。
//
// 没有确认路径时 Address 为空，但会把 Needs/BasePath 填上——
// 客户端据此知道「该问用户要什么」，而不是拿到空地址后无从下手。
func recipeOf(dt DataType, mode AccessMode) recipeResult {
	spec, ok := pageRecipes[dt]
	if !ok {
		return recipeResult{}
	}
	out := recipeResult{Parser: spec.parser, Needs: spec.needs}

	tgt, err := school.Resolve(school.TargetJiaowu)
	if err != nil {
		return out
	}

	if spec.path == "" {

		if spec.basePath != "" {
			out.BasePath = encodePath(tgt, spec.basePath, mode)
		}
		return out
	}
	out.Address = encodePath(tgt, spec.path, mode)
	return out
}

// encodePath 把台内路径按形态拼成完整地址（直连或编码）。
func encodePath(tgt school.Target, path string, mode AccessMode) string {
	if mode == AccessDirect {
		return tgt.Direct.String() + path
	}

	encoded, err := school.Encode(tgt.Direct.String() + path)
	if err != nil {
		return ""
	}
	return encoded
}

//go:embed schema/*.json
var schemaFS embed.FS

// schemaBaseURL 给每个 schema 一个稳定的绝对 URL。
//
// Compile 需要一个可解析的 loc；用裸文件名在部分实现里会被当成相对引用。
// 这些 schema 互相之间没有 $ref，所以这个 URL 不需要真的可访问。
const schemaBaseURL = "https://nongyu.local/schema/"

// SchemaValidator 持有全部 dataType 的已编译 schema。
//
// 编译后是只读的，可被多 goroutine 并发复用（jsonschema.Schema.Validate 是纯函数）。
type SchemaValidator struct {
	schemas map[DataType]*jsonschema.Schema
}

// NewSchemaValidator 读入并编译全部 schema。
//
// 任何一步失败都返回错误而不是降级：schema 是这道闸的全部依据，
// 缺一份或坏一份就意味着某类脏数据能进缓存，必须在启动期拦住。
func NewSchemaValidator() (*SchemaValidator, error) {
	files, err := fs.Glob(schemaFS, "schema/*.json")
	if err != nil {
		return nil, fmt.Errorf("jiaowu: 枚举 schema 文件失败: %w", err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("jiaowu: 没有找到任何 schema 文件")
	}
	sort.Strings(files)

	compiler := jsonschema.NewCompiler()
	v := &SchemaValidator{schemas: make(map[DataType]*jsonschema.Schema, len(files))}

	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		dt, ok := ParseDataType(name)
		if !ok {
			return nil, fmt.Errorf("jiaowu: schema 文件 %q 不对应任何已知 dataType", f)
		}

		raw, err := schemaFS.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("jiaowu: 读取 schema %q 失败: %w", f, err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("jiaowu: schema %q 不是合法 JSON: %w", f, err)
		}

		url := schemaBaseURL + name + ".json"
		if err := compiler.AddResource(url, doc); err != nil {
			return nil, fmt.Errorf("jiaowu: 注册 schema %q 失败: %w", f, err)
		}
		sch, err := compiler.Compile(url)
		if err != nil {
			return nil, fmt.Errorf("jiaowu: 编译 schema %q 失败: %w", f, err)
		}
		v.schemas[dt] = sch
	}

	missing := make([]string, 0)
	for _, dt := range KnownDataTypes() {
		if _, ok := v.schemas[dt]; ok {
			continue
		}
		if IsCachedDataType(dt) {
			missing = append(missing, string(dt))
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("jiaowu: 以下 dataType 缺少 schema 文件: %s", strings.Join(missing, ", "))
	}
	return v, nil
}

// Validate 校验一份回传体是否符合该 dataType 的 schema。
//
// 返回的错误会带上具体是哪个位置不符合（jsonschema 的定位信息），
// **只进日志与审计**，绝不回传给终端用户——那属于内部实现细节（#39 Q4 的口径）。
func (v *SchemaValidator) Validate(dt DataType, body []byte) error {
	if v == nil {
		return fmt.Errorf("jiaowu: schema 校验器为 nil")
	}
	sch, ok := v.schemas[dt]
	if !ok {
		return fmt.Errorf("jiaowu: dataType %q 没有对应的 schema", string(dt))
	}

	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("回传体不是合法 JSON: %w", err)
	}
	if err := sch.Validate(inst); err != nil {
		return fmt.Errorf("形状不符合 %s 的 schema: %w", string(dt), err)
	}
	return nil
}

// DataTypes 返回校验器已装载的类型（供自检与测试核对）。
func (v *SchemaValidator) DataTypes() []DataType {
	if v == nil {
		return nil
	}
	out := make([]DataType, 0, len(v.schemas))
	for dt := range v.schemas {
		out = append(out, dt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
