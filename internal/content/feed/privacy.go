package feed

// 数据来源与隐私边界（本仓的硬规则，改动前必读）。
//
// ## 规则（2026-12-10 维护者定）
//
//   - **农屿平台内用户的隐私不能泄露**；
//   - **i川农（icn）的数据可以正常使用**，包括活动联系人姓名、
//     手机号、QQ、群号——那是二课平台对外公布的组织联系方式，
//     不属于农屿用户的隐私。
//
// ## 为什么按「来源」而不是按「字段名」划界
//
// 同样是 `phones` 字段：
//   - 来自 icn 的活动描述 → 是活动负责人对外公布的联系方式，可用；
//   - 来自农屿用户档案 → 是平台内用户的个人手机号，不可用。
//
// 只看字段名会把两者一起处理掉（要么全删、要么全留），都错。
// 所以边界画在**数据从哪来**，不是**字段叫什么**。
//
// ## 农屿自有用户数据（绝不出现在任何公共输出）
//
// 来自 user_profiles / student_profiles / users 的这些列：
//
//	name            真实姓名（统一身份认证下发）
//	id_card_sealed  身份证密文
//	id_card_suffix4 身份证后四位
//	qq              QQ 号
//	mobile/phone    手机号
//	email           邮箱
//
// 公共输出（/feed、/posts、/chat、/friend 等所有用户可见接口）
// **一律不得出现上述任何值**。
//
// 对外展示用户身份时只能：
//   - 用 nickname（用户自设展示名）；
//   - nickname 为空时用「用户<id>」占位。
//
// 实现见 internal/app/feed_affinity_adapter.go 的 profileDisplayName。
//
// ## icn 数据（可以用）
//
// 来自二课平台 actList 的字段，包括正文里提取的联系人信息：
//
//	contactNames / phones / qqs / groupNos / scoreText
//
// 这些原样进 payload 供客户端展示。**摘要（summary）仍要去掉联系方式**——
// 列表页不需要展示手机号，那是详情页的事（见 summaryWithoutContact）。
//
// ## 自查方法
//
// 改任何对外返回结构前，问一句：这个值**从哪张表来的**？
//   - 从 icn 的 payload / 上游响应来 → 可以透出；
//   - 从农屿用户档案来 → 必须换成 nickname 或占位名。
//
// 有测试守着这条规则：
//   - internal/app/feed_privacy_test.go（展示名不含真名）
//   - internal/content/feed/contact_test.go（摘要不含联系方式）
